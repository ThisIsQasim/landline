package main

import (
	"cmp"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OIDC login (authorization code flow with PKCE) and signed cookies.

type oidcProvider struct {
	issuer       string
	clientID     string
	clientSecret string
	redirectURL  string
	client       *http.Client

	mu     sync.Mutex
	disc   *oidcDiscovery
	discAt time.Time
	keys   map[string]*rsa.PublicKey
	keysAt time.Time
}

type oidcDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

type idClaims struct {
	Iss               string   `json:"iss"`
	Sub               string   `json:"sub"`
	Aud               audience `json:"aud"`
	Exp               int64    `json:"exp"`
	Nonce             string   `json:"nonce"`
	Name              string   `json:"name"`
	PreferredUsername string   `json:"preferred_username"`
	Email             string   `json:"email"`
}

// audience accepts "aud" as a string or a list of strings.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

func newOIDC(issuer, clientID, clientSecret, redirectURL string) *oidcProvider {
	return &oidcProvider{issuer: issuer, clientID: clientID, clientSecret: clientSecret,
		redirectURL: redirectURL, client: &http.Client{Timeout: 10 * time.Second}}
}

func (o *oidcProvider) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := o.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// discovery fetches the provider's configuration, cached for an hour.
func (o *oidcProvider) discovery(ctx context.Context) (*oidcDiscovery, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.disc != nil && time.Since(o.discAt) < time.Hour {
		return o.disc, nil
	}
	var d oidcDiscovery
	u := strings.TrimSuffix(o.issuer, "/") + "/.well-known/openid-configuration"
	if err := o.getJSON(ctx, u, &d); err != nil {
		return nil, err
	}
	if d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" {
		return nil, errors.New("incomplete OIDC discovery document")
	}
	o.disc, o.discAt = &d, time.Now()
	return o.disc, nil
}

func (o *oidcProvider) authURL(ctx context.Context, state, nonce, verifier string) (string, error) {
	d, err := o.discovery(ctx)
	if err != nil {
		return "", err
	}
	challenge := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {o.clientID},
		"redirect_uri":          {o.redirectURL},
		"scope":                 {"openid profile email"},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}
	sep := "?"
	if strings.Contains(d.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	return d.AuthorizationEndpoint + sep + q.Encode(), nil
}

// exchange trades an authorization code for verified ID token claims.
func (o *oidcProvider) exchange(ctx context.Context, code, verifier, nonce string) (*idClaims, error) {
	d, err := o.discovery(ctx)
	if err != nil {
		return nil, err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {o.redirectURL},
		"code_verifier": {verifier},
		"client_id":     {o.clientID},
	}
	if o.clientSecret != "" { // confidential client; a public one relies on PKCE alone
		form.Set("client_secret", o.clientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var tok struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return nil, fmt.Errorf("token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK || tok.IDToken == "" {
		return nil, fmt.Errorf("token request failed: %s %s", resp.Status, tok.Error)
	}
	return o.verify(ctx, d, tok.IDToken, nonce)
}

func (o *oidcProvider) verify(ctx context.Context, d *oidcDiscovery, raw, nonce string) (*idClaims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed ID token")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSegment(parts[0], &hdr); err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("malformed ID token signature")
	}
	signed := []byte(parts[0] + "." + parts[1])
	switch hdr.Alg {
	case "RS256":
		key, err := o.key(ctx, d, hdr.Kid)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(signed)
		if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
			return nil, errors.New("bad ID token signature")
		}
	case "HS256": // providers without a signing key sign with the client secret
		if o.clientSecret == "" {
			return nil, errors.New("ID token is HS256, which needs a client secret: give the provider an RS256 signing key")
		}
		mac := hmac.New(sha256.New, []byte(o.clientSecret))
		mac.Write(signed)
		if !hmac.Equal(mac.Sum(nil), sig) {
			return nil, errors.New("bad ID token signature")
		}
	default:
		return nil, fmt.Errorf("unsupported ID token algorithm %q", hdr.Alg)
	}

	var c idClaims
	if err := decodeSegment(parts[1], &c); err != nil {
		return nil, err
	}
	wantIss := d.Issuer
	if wantIss == "" {
		wantIss = o.issuer
	}
	switch {
	case c.Iss != wantIss:
		return nil, fmt.Errorf("ID token issuer %q, want %q", c.Iss, wantIss)
	case !contains(c.Aud, o.clientID):
		return nil, errors.New("ID token is for another client")
	case time.Now().After(time.Unix(c.Exp, 0).Add(time.Minute)):
		return nil, errors.New("ID token expired")
	case nonce == "" || c.Nonce != nonce:
		return nil, errors.New("ID token nonce mismatch")
	case c.Sub == "":
		return nil, errors.New("ID token has no subject")
	}
	return &c, nil
}

// key returns the RSA key with the given ID, refetching the key set (at most
// once a minute) when it's unknown.
func (o *oidcProvider) key(ctx context.Context, d *oidcDiscovery, kid string) (*rsa.PublicKey, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if k := o.findKey(kid); k != nil {
		return k, nil
	}
	if time.Since(o.keysAt) < time.Minute {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := o.getJSON(ctx, d.JWKSURI, &set); err != nil {
		return nil, err
	}
	o.keys, o.keysAt = map[string]*rsa.PublicKey{}, time.Now()
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) > 4 {
			continue
		}
		o.keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if k := o.findKey(kid); k != nil {
		return k, nil
	}
	return nil, fmt.Errorf("unknown signing key %q", kid)
}

func (o *oidcProvider) findKey(kid string) *rsa.PublicKey {
	if k, ok := o.keys[kid]; ok {
		return k
	}
	if kid == "" && len(o.keys) == 1 {
		for _, k := range o.keys {
			return k
		}
	}
	return nil
}

func decodeSegment(seg string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return errors.New("malformed ID token")
	}
	return json.Unmarshal(b, v)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func randToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// sign and unsign protect cookie values with an HMAC over JSON.
func sign(key []byte, v any) (string, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func unsign(key []byte, s string, v any) error {
	p, sigStr, ok := strings.Cut(s, ".")
	if !ok {
		return errors.New("malformed signed value")
	}
	payload, err1 := base64.RawURLEncoding.DecodeString(p)
	sig, err2 := base64.RawURLEncoding.DecodeString(sigStr)
	if err1 != nil || err2 != nil {
		return errors.New("malformed signed value")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	if !hmac.Equal(mac.Sum(nil), sig) {
		return errors.New("bad signature")
	}
	return json.Unmarshal(payload, v)
}

// verifyAccess checks a JWT access token that the provider issued to this
// client, for an API request. It must be RS256: the client is public, so it
// has no secret to sign with.
func (o *oidcProvider) verifyAccess(ctx context.Context, raw string) (*idClaims, error) {
	d, err := o.discovery(ctx)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSegment(parts[0], &hdr); err != nil {
		return nil, err
	}
	if hdr.Alg != "RS256" {
		return nil, fmt.Errorf("unsupported algorithm %q: give the provider an RS256 signing key", hdr.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("malformed signature")
	}
	key, err := o.key(ctx, d, hdr.Kid)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		return nil, errors.New("bad signature")
	}
	var c idClaims
	if err := decodeSegment(parts[1], &c); err != nil {
		return nil, err
	}
	switch {
	case c.Iss != cmp.Or(d.Issuer, o.issuer):
		return nil, fmt.Errorf("issuer %q", c.Iss)
	case !contains(c.Aud, o.clientID):
		return nil, errors.New("token is for another client")
	case time.Now().After(time.Unix(c.Exp, 0)):
		return nil, errors.New("token expired")
	case c.Sub == "":
		return nil, errors.New("token has no subject")
	}
	return &c, nil
}
