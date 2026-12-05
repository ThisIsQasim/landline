# Generates greeting.alaw (raw G.711 A-law, 8 kHz mono) from text with Piper.
# Runs inside a python:3.12-slim container and writes the audio to stdout:
#
#   sudo docker run --rm -i python:3.12-slim sh -s -- "Your message." [voice] \
#     < scripts/make-greeting.sh > greeting.alaw
#
# The voice defaults to en_US-lessac-medium; any Piper voice name works. The
# optional third argument is Piper's length scale: below 1 speaks faster.
set -e
TEXT="${1:-Hello, you have reached this number. This call is being answered automatically. Please try again later. Goodbye.}"
VOICE="${2:-en_US-lessac-medium}"
LENGTH="${3:-1}"
pip install -q piper-tts >/dev/null 2>&1
cd /tmp
python3 -m piper.download_voices "$VOICE" >/dev/null 2>&1
printf '%s\n' "$TEXT" | python3 -m piper -m "$VOICE.onnx" --length-scale "$LENGTH" -f msg.wav >/dev/null 2>&1
python3 - <<'PY'
import audioop, wave, sys
w = wave.open("/tmp/msg.wav")
assert w.getnchannels() == 1 and w.getsampwidth() == 2, (w.getnchannels(), w.getsampwidth())
pcm = w.readframes(w.getnframes())
pcm8k, _ = audioop.ratecv(pcm, 2, 1, w.getframerate(), 8000, None)
pcm8k = audioop.mul(pcm8k, 2, 0.9)
lead = b"\x00\x00" * 4000  # 0.5 s of silence first so the start isn't clipped
sys.stdout.buffer.write(audioop.lin2alaw(lead + pcm8k, 2))
print(f"{len(pcm8k) / 16000:.1f}s of speech", file=sys.stderr)
PY
