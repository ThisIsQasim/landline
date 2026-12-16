package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// An MCP server at /mcp through which other assistants place calls that
// Gemini talks on. Clients sign in with the same provider as the web app,
// as a public client of its own, and send its access token.

// keptCalls is how many finished calls get_call can still report on.
const keptCalls = 50

type mcpServer struct {
	phone    *Phone
	ws       *webServer
	provider *oidcProvider

	mu    sync.Mutex
	calls []*placedCall // oldest first
}

type placeCallArgs struct {
	To       string `json:"to" jsonschema:"a phone number, or the name of one of your contacts"`
	Mode     string `json:"mode,omitempty" jsonschema:"ai (the default): the voice AI carries out the task, and the user can listen in or take over from the Landline app. hand_over: no AI; once they answer, a hold message plays and the user is told to join in the app. screened_hand_over: the voice AI listens silently and gets through phone menus, then hands the call to the user once a real person is talking; it hangs up on voicemail without bothering the user"`
	Task     string `json:"task,omitempty" jsonschema:"for ai: what the call is for, with everything needed to carry it out: who is being called, what to ask or say, names, times and limits on what may be agreed. For screened_hand_over: optional directions for getting through phone menus. Not used by hand_over"`
	Language string `json:"language,omitempty" jsonschema:"for ai: language to speak, such as Urdu"`
}

type findContactsArgs struct {
	Query string `json:"query" jsonschema:"part of a name, a company, or a relationship such as brother"`
}

// person is a contact as find_contacts gives them.
type person struct {
	Name    string   `json:"name"`
	Company string   `json:"company,omitempty"`
	Numbers []string `json:"numbers" jsonschema:"each with its label"`
	Related []string `json:"related,omitempty" jsonschema:"this person's relations, as relationship: name"`
}

type foundContacts struct {
	You      string   `json:"you" jsonschema:"the signed-in person's name: the relations on their own card are theirs"`
	Contacts []person `json:"contacts"`
}

type getCallArgs struct {
	ID    string `json:"id"`
	Wait  int    `json:"wait_seconds,omitempty" jsonschema:"wait up to this many seconds (at most 50) for what until says"`
	Until string `json:"until,omitempty" jsonschema:"what to wait for: ended (the default), or answered: picked up, or for screened_hand_over, picked up by a real person. Either returns once the call has ended"`
}

type endCallArgs struct {
	ID string `json:"id"`
}

func (ws *webServer) mountMCP(mux *http.ServeMux, base string) {
	m := &mcpServer{phone: ws.phone, ws: ws, provider: newOIDC(mcpIssuer, mcpClientID, "", "")}
	s := mcp.NewServer(&mcp.Implementation{Name: "landline", Version: "1.0.0"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "place_call", Description: "Call a phone number, and have a voice AI carry out a task on it, " +
		"or ring them for the user to talk to in the Landline app (see mode). " +
		"Returns at once with an ID: follow the call with get_call. This places a real phone call, and only one can be on the line at a time."},
		tool(m.placeCall))
	mcp.AddTool(s, &mcp.Tool{Name: "find_contacts", Description: "Search your contacts by name, company or relationship. " +
		"Relations are listed on the card they belong to: to find who your brother is, search brother, read the related list " +
		"on your own card, then search that name for their number."},
		m.findContacts)
	mcp.AddTool(s, &mcp.Tool{Name: "get_call", Description: "The status, transcript and outcome of a call placed with place_call, " +
		"and for calls handed to the user, whether they've joined."},
		tool(m.getCall))
	mcp.AddTool(s, &mcp.Tool{Name: "end_call", Description: "Hang up a call placed with place_call."},
		tool(m.endCall))

	meta := base + "/.well-known/oauth-protected-resource/mcp"
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true,
			// It refuses a proxy on the same host; every request needs a token anyway.
			DisableLocalhostProtection: true})
	endpoint := auth.RequireBearerToken(m.verify, &auth.RequireBearerTokenOptions{ResourceMetadataURL: meta})(handler)
	for _, method := range []string{"GET", "POST", "DELETE"} {
		mux.Handle(method+" /mcp", endpoint)
	}
	resource := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:             base + "/mcp",
		AuthorizationServers: []string{mcpIssuer},
		ScopesSupported:      []string{"openid", "profile", "email", "offline_access"},
	})
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"} {
		mux.Handle("GET "+path, resource)
		mux.Handle("OPTIONS "+path, resource)
	}
}

func (m *mcpServer) verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	c, err := m.provider.verifyAccess(ctx, token)
	if err != nil {
		log.Printf("mcp: token refused: %v", err)
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{UserID: c.Sub, Expiration: time.Unix(c.Exp, 0),
		Extra: map[string]any{"name": cmp.Or(c.Name, c.PreferredUsername, c.Email, c.Sub)}}, nil
}

// tool adapts a handler to the SDK, giving it the signed-in person.
func tool[A any](f func(ctx context.Context, who *auth.TokenInfo, args A) (callReport, error)) mcp.ToolHandlerFor[A, callReport] {
	return func(ctx context.Context, req *mcp.CallToolRequest, args A) (*mcp.CallToolResult, callReport, error) {
		if req.Extra == nil || req.Extra.TokenInfo == nil {
			return nil, callReport{}, errors.New("not signed in")
		}
		r, err := f(ctx, req.Extra.TokenInfo, args)
		return nil, r, err
	}
}

// dialNumber is a number as it's dialled, the way the web app's dialNumber
// writes it: digits, with a Pakistani country code turned into a leading 0.
func dialNumber(s string) string {
	s = strings.TrimPrefix(strings.TrimSpace(s), "tel:")
	d := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	switch {
	case strings.HasPrefix(s, "+") && strings.HasPrefix(d, "92"):
		return "0" + d[2:]
	case strings.HasPrefix(s, "+"):
		return "+" + d
	case strings.HasPrefix(d, "0092"):
		return "0" + d[4:]
	}
	return d
}

// phoneText is what a number can be written with, as opposed to a name.
var phoneText = regexp.MustCompile(`^(tel:)?[0-9+*#(). \-\x{00a0}\x{200e}\x{200f}\x{202a}-\x{202c}]+$`)

// resolve turns what was asked for into a number, and the contact's name.
func resolve(user, to string) (number, name string, err error) {
	to = strings.TrimSpace(to)
	d, err := callDB()
	if err != nil {
		return "", "", err
	}
	if phoneText.MatchString(to) {
		if number = dialNumber(to); !dialable.MatchString(number) {
			return "", "", fmt.Errorf("%q is not a phone number", to)
		}
		return number, contactName(d, user, number), nil
	}
	if to == "" {
		return "", "", errors.New("no one to call")
	}
	all, err := allContacts(d, user)
	if err != nil {
		return "", "", err
	}
	// A full name wins over names that only contain it.
	var found, exact []contact
	for _, c := range all {
		if strings.EqualFold(c.Name, to) {
			exact = append(exact, c)
		}
		if strings.Contains(strings.ToLower(c.Name), strings.ToLower(to)) && len(found) < maxFound {
			found = append(found, c)
		}
	}
	if len(exact) > 0 {
		found = exact
	}
	switch len(found) {
	case 0:
		return "", "", fmt.Errorf("no contact matches %q", to)
	case 1:
		if number = dialNumber(found[0].Number); !dialable.MatchString(number) {
			return "", "", fmt.Errorf("%s's number %q can't be dialled", found[0].Name, found[0].Number)
		}
		return number, found[0].Name, nil
	}
	var list []string
	for _, c := range found {
		list = append(list, strings.TrimSpace(fmt.Sprintf("%s %s %s", c.Name, c.Label, c.Number)))
	}
	return "", "", fmt.Errorf("%q matches several numbers, call one of them by number: %s", to, strings.Join(list, "; "))
}

// maxFound is how many people find_contacts gives at most.
const maxFound = 20

func (m *mcpServer) findContacts(_ context.Context, req *mcp.CallToolRequest, args findContactsArgs) (*mcp.CallToolResult, foundContacts, error) {
	out := foundContacts{Contacts: []person{}}
	if req.Extra == nil || req.Extra.TokenInfo == nil {
		return nil, out, errors.New("not signed in")
	}
	who := req.Extra.TokenInfo
	q := strings.ToLower(strings.TrimSpace(args.Query))
	if q == "" {
		return nil, out, errors.New("say who to search for in query")
	}
	d, err := callDB()
	if err != nil {
		return nil, out, err
	}
	all, err := allContacts(d, who.UserID)
	if err != nil {
		return nil, out, err
	}
	out.You, _ = who.Extra["name"].(string)
	for _, c := range all {
		if !strings.Contains(strings.ToLower(c.Name+"\n"+c.Org+"\n"+c.Related), q) {
			continue
		}
		if n := len(out.Contacts); n == 0 || out.Contacts[n-1].Name != c.Name {
			if n == maxFound {
				break
			}
			p := person{Name: c.Name, Company: c.Org}
			if c.Related != "" {
				p.Related = strings.Split(c.Related, "\n")
			}
			out.Contacts = append(out.Contacts, p)
		}
		p := &out.Contacts[len(out.Contacts)-1]
		p.Numbers = append(p.Numbers, strings.TrimSpace(c.Number+" "+c.Label))
	}
	return nil, out, nil
}

// allContacts is all of user's contacts, a number each, by name.
func allContacts(d *sql.DB, user string) ([]contact, error) {
	rows, err := d.Query(`SELECT name, number, label, org, related FROM contacts WHERE user = ? ORDER BY name`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []contact
	for rows.Next() {
		var c contact
		if err := rows.Scan(&c.Name, &c.Number, &c.Label, &c.Org, &c.Related); err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

// takeAllowance counts a call against the day's limit.
func takeAllowance() (refund func(), err error) {
	d, err := callDB()
	if err != nil {
		return nil, err
	}
	if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS ai_calls (at INTEGER NOT NULL)`); err != nil {
		return nil, err
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM ai_calls WHERE at > ?`, time.Now().Add(-24*time.Hour).UnixMilli()).Scan(&n); err != nil {
		return nil, err
	}
	if n >= aiCallsPerDay {
		return nil, fmt.Errorf("the limit of %d calls in 24 hours is used up", aiCallsPerDay)
	}
	res, err := d.Exec(`INSERT INTO ai_calls (at) VALUES (?)`, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	return func() {
		id, _ := res.LastInsertId()
		if _, err := d.Exec(`DELETE FROM ai_calls WHERE rowid = ?`, id); err != nil {
			log.Printf("mcp: %v", err)
		}
	}, nil
}

func (m *mcpServer) placeCall(_ context.Context, who *auth.TokenInfo, args placeCallArgs) (none callReport, err error) {
	mode := cmp.Or(args.Mode, modeAI)
	switch mode {
	case modeAI:
		if strings.TrimSpace(args.Task) == "" {
			return none, errors.New("say what the call is for in task")
		}
	case modeHandOver, modeScreened:
	default:
		return none, fmt.Errorf("mode %q is not one of %s, %s or %s", args.Mode, modeAI, modeHandOver, modeScreened)
	}
	number, name, err := resolve(who.UserID, args.To)
	if err != nil {
		return none, err
	}
	var busy bool
	m.phone.do(func() { busy = m.phone.call != nil })
	if busy {
		return none, errors.New("another call is in progress")
	}
	// Only calls Gemini is on count against the day's limit.
	refund := func() {}
	var a *aiCall
	if mode != modeHandOver {
		if refund, err = takeAllowance(); err != nil {
			return none, err
		}
		if a, err = newAICall(args.Task, args.Language, mode == modeScreened); err != nil {
			refund()
			log.Printf("AI call: %v", err)
			return none, err
		}
		a.phone = m.phone
	}
	user, _ := who.Extra["name"].(string)
	p := newPlaced(m.ws, mode, who.UserID, user, number, name, a)
	m.phone.do(func() {
		var c *Call
		if c, err = m.phone.dial(number, p, p.notify); c != nil {
			p.call, p.live.call = c, c
			m.ws.setLive(p.live)
			if a != nil {
				a.call = c
			}
			// The user's own call, which any of their pages can join.
			c.user, c.sub = user, who.UserID
			if mode == modeAI {
				c.recordFrom = number
			}
			m.phone.publish()
		}
	})
	if err != nil {
		refund()
		if a != nil {
			a.abandon()
		}
		p.live.end()
		return none, err
	}
	if a != nil {
		go a.run()
	}
	go p.watchRing()
	log.Printf("mcp: %s is calling %s (%s)", user, number, mode)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.calls = append(m.calls, p); len(m.calls) > keptCalls {
		m.calls = m.calls[1:]
	}
	return p.report(), nil
}

func (m *mcpServer) find(user, id string) (*placedCall, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.calls {
		if p.id == id && p.sub == user {
			return p, nil
		}
	}
	return nil, errors.New("no such call")
}

func (m *mcpServer) getCall(ctx context.Context, who *auth.TokenInfo, args getCallArgs) (callReport, error) {
	a, err := m.find(who.UserID, args.ID)
	if err != nil {
		return callReport{}, err
	}
	until := cmp.Or(args.Until, "ended")
	if until != "ended" && until != "answered" {
		return callReport{}, fmt.Errorf("until %q is not ended or answered", args.Until)
	}
	if wait := min(args.Wait, 50); wait > 0 {
		deadline := time.After(time.Duration(wait) * time.Second)
		for {
			changed := a.changes() // before looking, so a change meanwhile isn't missed
			if a.reached(until) {
				break
			}
			select {
			case <-changed:
				continue
			case <-ctx.Done():
			case <-deadline:
			}
			break
		}
	}
	return a.report(), nil
}

func (m *mcpServer) endCall(_ context.Context, who *auth.TokenInfo, args endCallArgs) (callReport, error) {
	a, err := m.find(who.UserID, args.ID)
	if err != nil {
		return callReport{}, err
	}
	a.hangup()
	return a.report(), nil
}
