# The web app is prebuilt into web/ and embedded in the binary, so only Go
# is built here. It cross-compiles, so every platform builds natively.
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /landline .

FROM debian:stable-slim
RUN apt-get update && \
    apt-get upgrade -y && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    ca-certificates \
    tzdata && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/*
COPY --from=build /landline /usr/local/bin/landline
VOLUME /data
EXPOSE 8080/tcp
ENTRYPOINT ["/usr/local/bin/landline"]
