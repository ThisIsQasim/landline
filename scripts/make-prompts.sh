#!/bin/sh
# Generates every voicemail prompt into the directory given (default
# ./prompts) using make-greeting.sh in Docker. Copy the result to
# PROMPTS_DIR.
set -e
cd "$(dirname "$0")/.."
OUT="${1:-prompts}"
mkdir -p "$OUT"
gen() {
  sudo docker run --rm -i python:3.12-slim sh -s -- "$2" \
    < scripts/make-greeting.sh > "$OUT/$1.alaw"
}
gen greeting "Hello, you have reached this number. Please leave a message after the tone, and press any key when you are done." &
gen saved "Your message has been saved. Goodbye." &
gen pin "Please enter your PIN, then press hash." &
gen wrong-pin "That PIN is not correct. Goodbye." &
gen no-messages "You have no messages. Goodbye." &
gen end "End of messages. Goodbye." &
wait
