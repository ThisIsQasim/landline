# landline

Voicemail for a landline IMS line. It registers the number and answers incoming calls after a short ring, and has a web app for messages and calls.

- **Callers** hear the greeting and a beep, then are recorded until they press any key, hang up, or reach 5 minutes. Recordings of a second or more are saved as A-law WAV files.
- **The owner** presses `*` during the greeting, enters the PIN and presses `#` to hear every saved message, oldest first.

Keys arrive as RTP telephone events (RFC 4733) or SIP INFO.

## Configuration

All settings come from the environment.

| Variable | Default | Meaning |
| --- | --- | --- |
| `PROXY_IP` | required | SIP proxy |
| `SOURCE_IP` | required | Address given as ours in SIP headers and SDP |
| `LOCAL_IP` | required | Local address to bind SIP and RTP on |
| `SIP_USERNAME`, `SIP_PASSWORD` | required | SIP credentials |
| `SIP_DIGEST_USERNAME` | `SIP_USERNAME` | User name for digest authentication |
| `PROXY_PORT` | `5060` | SIP proxy port |
| `SIP_PORT` | `5060` | Local SIP port |
| `RTP_PORTS` | `10000-20000` | Local audio ports; each call takes the next free one, wrapping around |
| `SIP_DOMAIN` | required | SIP domain |
| `USER_AGENT` | `landline/1.0` | User-Agent header on SIP requests |
| `REGISTER_EXPIRES` | `600` | Registration time requested, in seconds |
| `REGISTER_RETRY` | `30s` | Wait before retrying a failed registration |
| `RING_FOR` | `3s` | Ring time before the voicemail answers |
| `BROWSER_RING` | `20s` | Ring time before the voicemail answers while a web page is open to answer |
| `PROMPTS_DIR` | `/data/prompts` | Prompt audio |
| `MESSAGES_DIR` | `/data/messages` | Voicemail messages |
| `RECORDINGS_DIR` | `/data/recordings` | Recorded calls |
| `VOICEMAIL_PIN` | none | Owner PIN for message playback |
| `MAX_RECORDING` | `5m` | Longest voicemail message |
| `MIN_RECORDING` | `1s` | Shorter voicemail messages and call recordings aren't saved |
| `PIN_TIMEOUT` | `15s` | Time allowed between PIN digits |
| `SESSION_TTL` | `168h` | How long a web sign-in lasts, as a duration such as `24h` (Go has no day unit) |
| `WEBRTC_PORT` | none | UDP port for WebRTC call audio; without it calls carry their audio over the WebSocket |
| `WEBRTC_HOSTS` | none | Comma-separated addresses browsers can reach `WEBRTC_PORT` at, such as a LAN address |
| `WEBRTC_STUN` | `stun.l.google.com:19302` | STUN server for finding the public address, which browsers are also offered; empty to skip |
| `HEAL_WEBHOOK` | none | URL POSTed when SIP registration fails or a connected call gets no audio |
| `GEMINI_API_KEY` | none | Google Gemini API key, for calls placed over MCP |
| `MCP_CLIENT_ID` | none | OIDC public client that MCP clients sign in as; with `GEMINI_API_KEY`, serves `/mcp` |
| `MCP_ISSUER` | `OIDC_ISSUER` | Issuer of that client's access tokens |
| `GEMINI_MODEL` | `gemini-4-live` | Gemini Live model |
| `GEMINI_TRANSCRIBE_MODEL` | `gemini-flash-latest` | Gemini model that transcribes recordings and voicemail messages when asked |
| `AI_MAX_CALL` | `5m` | Longest call Gemini talks on; keep under Gemini's 10-minute connection limit |
| `AI_CALLS_PER_DAY` | `20` | Calls Gemini may place in 24 hours |

With no PIN set, `*` does nothing.

Web calls send their audio over WebRTC (DTLS-SRTP, G.711 A-law passed through untouched) when the browser can reach `WEBRTC_PORT`, and over the call's WebSocket otherwise, switching whenever the WebRTC path comes up or drops. Browsers are offered the same port on every address, so it must be reachable under that number on each. Pages send a heartbeat every 10 seconds; one silent for 30 seconds no longer counts as able to answer, so calls go to the voicemail after `RING_FOR`.

A web call can be recorded, both sides mixed into one track, from Record to Stop as often as needed. Each stretch is saved in `RECORDINGS_DIR` as an A-law WAV file when the call ends, and played from the call's row in Recents. The other party isn't told.

The client registers at start and renews as needed. A failed registration is retried every `REGISTER_RETRY`, and meanwhile the web UI shows the line as down. It stays up until it gets SIGINT, SIGTERM or SIGHUP. Then it hangs up any call and deregisters. SIGKILL can't be caught, so after one the registration lapses on its own within `REGISTER_EXPIRES` seconds.

## Contacts

Each person's contacts give callers their names, in their own lists, call screens and notifications only. They come from a vCard file imported in the menu (on an iPhone: Contacts, Lists, long-press a list, Export), or from a Shortcut that sends them whenever it runs. Each upload replaces that person's previous contacts.

The Shortcut connects without any password. It asks for a token, opens a page where the person signs in and approves it, and from then on sends contacts with that token. The token only lets it replace that person's contacts, and the server keeps only its hash. Connecting another Shortcut, or Disconnect in the menu, ends the old one.

To build the Shortcut, named Landline Contacts, in the Shortcuts app:

1. **Get File** `Landline/token.txt` from the Shortcuts folder, with Error If Not Found off.
2. **If** File does not have any value:
   1. **Get Contents of URL** `https://landline.example.com/api/contacts/token`, method POST.
   2. **Get Dictionary Value** `token` from it, then **Save File** to `Landline/token.txt`, with Ask Where to Save off and Overwrite on.
   3. **Get Dictionary Value** `url` from the Contents of URL, then **Show Web Page** with it. Sign in, tap Connect, then close the window to go back to the Shortcut.
   4. **Set Variable** Token to the dictionary's `token`.
3. **Otherwise**: **Set Variable** Token to File.
4. **Find Contacts**, with no filter, and **Make Archive** of them as a .zip: a vCard file for each contact.
5. **Get Contents of URL** `https://landline.example.com/api/contacts/sync`, method POST, header `Authorization` set to `Bearer ` and Token, request body File, set to the Archive. A Form body sends only the contacts' names, and a File body of the contacts themselves only the first one.
6. **If** Contents of URL contains `not connected`: **Delete File** `Landline/token.txt`, so the next run connects again. **Otherwise, if** it doesn't contain `saved`: **Show Alert** with Contents of URL.

Then add a Personal Automation in Shortcuts, at a time of day, daily, set to run immediately, that runs it.

## AI calls

With `GEMINI_API_KEY` and `MCP_CLIENT_ID` set, landline is an MCP server at `PUBLIC_URL/mcp`, through which an assistant places calls. It has seven tools: `find_contacts` (by name, company or relationship), `place_call` (a number or a contact's name, and a mode), `get_call` (status, transcript and outcome, waiting if asked until the call is answered or ends), `end_call`, `get_call_log` (searched by name or number, and filtered by mode, voice AI and more), `get_transcript` (a logged AI call's task, outcome and transcript) and `download`. `download` gives a link to a message or recording as a WAV file, which works for 10 minutes without signing in, until the server restarts.

`place_call` has three modes:

- `ai`: Gemini Live carries out a task. It gets straight to it without introducing itself, presses keys for automated menus and hangs up when done. These calls are recorded.
- `hand_over`: the call is for you. Once it's answered, the `hold` prompt plays and your devices are notified. Join within a minute or it hangs up.
- `screened_hand_over`: Gemini listens without speaking and gets through automated menus, then hands the call over as `hand_over` does once a person answers. It hangs up on voicemail without notifying you.

Each call is yours: any of your devices can join it from the banner, as with calls you place. Joining while Gemini has the call listens in, and Take over ends Gemini's part. In Recents, an AI call shows its outcome, with the transcript under a tap. Messages and recordings can be shared, or downloaded where the browser can't share files.

Calls Gemini is on count against `AI_CALLS_PER_DAY`, and their audio goes to Google.

Clients sign in with the OIDC provider. Give it a public client with PKCE, an RS256 signing key, the `offline_access` scope and the clients' redirect URIs, and set `MCP_CLIENT_ID` to its ID. Who may place calls is set by the provider's application bindings. In Claude Code:

```
claude mcp add --transport http --client-id <id> --callback-port 8765 landline https://landline.example.com/mcp
```

The redirect URI for that is `http://localhost:8765/callback`, and for claude.ai `https://claude.ai/api/mcp/auth_callback`.

## Build

The web app is built into `web/` and embedded in the binary, so rebuild it after changing `ui/`:

```
(cd ui && npm ci && npm run build)
go test ./...
CGO_ENABLED=0 go build -o landline .
```

## Deploy

Images for amd64 and arm64 are published to `ghcr.io/thisisqasim/landline`: `latest` from main, and a version tag for each `v*` release. Mount a volume at `/data` for prompts, messages and the call log. The container needs the SIP, audio and WebRTC ports reachable on the addresses in its settings, so host networking suits it best.

The binary is self-contained, so it also runs without the image.

## Prompts

Prompts are raw G.711 A-law, 8 kHz mono, read fresh on every call: `greeting`, `saved`, `hold`, `pin`, `wrong-pin`, `no-messages` and `end`, each with an `.alaw` extension. `scripts/make-prompts.sh` generates all of them with Piper in Docker. For one prompt with your own text:

```
sudo docker run --rm -i python:3.12-slim sh -s -- "Your message." \
  < scripts/make-greeting.sh > greeting.alaw
```

## Licence

Apache License 2.0. See [LICENSE](LICENSE).
