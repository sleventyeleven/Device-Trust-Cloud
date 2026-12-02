# Build context is the repository's webhook/ directory:
#   docker build -f images/webhook/Dockerfile webhook
# (the push-images.sh scripts in aws-lite and gcp-lite do this.)
#
# Both base images are pinned by digest (the tags are for the reader; see
# ../README.md for how to refresh them).
FROM golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/dtw .

# The :nonroot variant of the same image: uid/gid 65532, no shell, no writable
# paths the server needs (the state is in DynamoDB or Firestore, the
# certificate and key are read from mounted files).
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/dtw /dtw
USER 65532:65532
ENTRYPOINT ["/dtw"]
