#!/bin/sh
# Generates every voicemail prompt into the directory given (default
# ./prompts) using make-greeting.sh in Docker. Copy the result to
# PROMPTS_DIR. Prompts callers hear are in English, then Urdu; the
# owner's prompts are English only.
set -e
cd "$(dirname "$0")/.."
OUT="${1:-prompts}"
mkdir -p "$OUT"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
URDU=ur_PK-aegis_female-medium
URDU_LENGTH=0.75 # the Urdu voice is slow at its default pace
# Write lowercase "pin": Piper spells out "PIN" letter by letter.
tts() { # tts file text [voice] [length scale]
  sudo docker run --rm -i python:3.12-slim sh -s -- "$2" "${3:-}" "${4:-}" \
    < scripts/make-greeting.sh > "$1"
}
gen() { tts "$OUT/$1.alaw" "$2"; }
gen2() { # English, then Urdu
  tts "$TMP/$1.en" "$2" && tts "$TMP/$1.ur" "$3" "$URDU" "$URDU_LENGTH" &&
    cat "$TMP/$1.en" "$TMP/$1.ur" > "$OUT/$1.alaw"
}
gen2 greeting "You have reached this number. Please leave a message after the tone, and press any key when you are done." \
  "آپ نے اس نمبر پر رابطہ کیا ہے۔ براہِ کرم بِیپ کے بعد اپنا پیغام ریکارڈ کریں، اور مکمل ہونے پر کوئی بھی بٹن دبائیں۔" &
gen2 saved "Your message has been saved." "آپ کا پیغام محفوظ کر لیا گیا ہے۔" &
gen2 hold "Please hold, connecting you now." \
  "براہِ کرم لائن پر رہیں، آپ کا رابطہ کروایا جا رہا ہے۔" &
gen pin "Please enter your pin, then press hash." &
gen wrong-pin "That pin is not correct. Goodbye." &
gen no-messages "You have no messages. Goodbye." &
gen end "End of messages. Goodbye." &
wait
