# Build context is the repository's webhook/ directory:
#   docker build -f images/webhook/Dockerfile webhook
# (the push-images.sh scripts in aws-lite and gcp-lite do this.)
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/dtw .

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/dtw /dtw
ENTRYPOINT ["/dtw"]
