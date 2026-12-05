# phone

Voicemail for an IMS phone line. It registers the number and answers incoming calls after a short ring. Go standard library only.

- **Callers** hear the greeting and a beep, then are recorded until they press any key, hang up, or reach 3 minutes. Recordings of a second or more are saved as A-law WAV files.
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
| `MESSAGES_DIR` | `/data/messages` | Saved recordings |
| `VOICEMAIL_PIN` | none | Owner PIN for message playback |
| `MAX_RECORDING` | `3m` | Longest recording |
| `MIN_RECORDING` | `1s` | Shorter recordings aren't saved |
| `PIN_TIMEOUT` | `15s` | Time allowed between PIN digits |

With no PIN set, `*` does nothing.

The client registers at start and renews as needed. A failed registration is retried every `REGISTER_RETRY`, and meanwhile the web UI shows the line as down. It stays up until it gets SIGINT, SIGTERM or SIGHUP. Then it hangs up any call and deregisters. SIGKILL can't be caught, so after one the registration lapses on its own within `REGISTER_EXPIRES` seconds.

## Build

```
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o phone .
```

## Deploy

The binary is self-contained.

## Prompts

Prompts are raw G.711 A-law, 8 kHz mono, read fresh on every call: `greeting`, `saved`, `pin`, `wrong-pin`, `no-messages` and `end`, each with an `.alaw` extension. `scripts/make-prompts.sh` generates all of them with Piper in Docker. For one prompt with your own text:

```
sudo docker run --rm -i python:3.12-slim sh -s -- "Your message." \
  < scripts/make-greeting.sh > greeting.alaw
```
