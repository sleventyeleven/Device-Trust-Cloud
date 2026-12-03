# syntax=docker/dockerfile:1
# nginx, step-ca and the webhook in ONE image, plus the AWS Lambda Web Adapter, so the CA can run as a Lambda function
# behind a function URL (aws-lambda/). Every base is pinned by digest, with the tag kept for the reader; see
# ../pin-base-images.sh to refresh them. Build context is this directory, plus two named contexts that
# aws-lambda/scripts/push-image.sh supplies:
#   --build-context webhook=<repo>/webhook   --build-context nginxfiles=<repo>/images/nginx
# It builds for linux/amd64 or linux/arm64 without running any target-architecture code (every RUN is on the build
# platform), so an arm64 image can be built on an amd64 host with no emulation.
FROM public.ecr.aws/awsguru/aws-lambda-adapter:1.1.0@sha256:17cfd08eff1dfea3f6a9a1e9c65fdac80aa4919b6085e746615530f43f57d2f1 AS adapter
FROM smallstep/step-ca:0.30.2@sha256:a2b17872915c193259b75a5474c398326f41bd199f0842093e52cf4182bc8270 AS stepca

FROM --platform=$BUILDPLATFORM golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build
WORKDIR /src
COPY --from=webhook go.mod go.sum ./
RUN go mod download
COPY --from=webhook . .
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/dtw .

# start.sh: strip carriage returns (a Windows checkout adds them) and make it executable.
FROM --platform=$BUILDPLATFORM alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2 AS prep
COPY start.sh /start.sh
RUN tr -d '\r' < /start.sh > /start.lf && mv /start.lf /start.sh && chmod 755 /start.sh

FROM nginx:1.30.8-alpine3.24-slim@sha256:e9eaa7298465eab06d618c51556fdcf3fb5061f9ff40bd28ee898fbd7ee7f900
COPY --from=adapter /lambda-adapter /opt/extensions/lambda-adapter
COPY --from=stepca /usr/local/bin/step-ca /usr/local/bin/step-ca
COPY --from=build /out/dtw /usr/local/bin/dtw
COPY --from=nginxfiles nginx.conf /etc/nginx/nginx.conf
COPY --from=nginxfiles default.conf.template /etc/nginx/templates/default.conf.template
COPY --from=prep /start.sh /usr/local/bin/start.sh

# The adapter talks plain HTTP to nginx and waits for /healthz (nginx asks step-ca for the SCEP capabilities) before it
# tells Lambda the environment is ready, so a bad configuration never serves. Lambda runs the image as an unprivileged
# user with a read-only root filesystem; everything the processes write goes under /tmp.
ENV AWS_LWA_PORT=8080 \
    AWS_LWA_READINESS_CHECK_PATH=/healthz \
    AWS_LWA_READINESS_CHECK_PORT=8080 \
    DTW_SCEP_PROVISIONER=device-trust-scep \
    DTW_RENEW_PROVISIONER=device-trust-scep-renew
# The function runs as uid 1051, the unprivileged user Lambda uses for container images; naming it here makes
# the image run as that user anywhere else too (a plain docker run, an image scanner), so nothing depends on Lambda for it.
# Every file the processes write is under /tmp, which the image leaves for the runtime to provide (a read-only root).
USER 1051:1051
ENTRYPOINT ["/usr/local/bin/start.sh"]
CMD []
