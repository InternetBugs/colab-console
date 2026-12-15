# syntax=docker/dockerfile:1
FROM python:3.12-slim AS runtime
ENV HOME=/var/lib/colab-console/home \
    COLAB_STUDIO_DATA_DIR=/var/lib/colab-console/home/data \
    COLAB_CONSOLE_KEYRING=1 \
    PATH=/opt/colab-console/venv/bin:$PATH \
    PYTHONDONTWRITEBYTECODE=1
RUN apt-get update && apt-get install -y --no-install-recommends openssh-client ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && python3 -m venv /opt/colab-console/venv \
    && /opt/colab-console/venv/bin/pip install --no-cache-dir google-colab-cli==0.8.1 cryptography keyring \
    && groupadd -g 10001 console && useradd -u 10001 -g console -d "$HOME" -s /usr/sbin/nologin console \
    && install -d -m 0700 -o console -g console "$HOME"
USER 10001:10001
WORKDIR /var/lib/colab-console/home
ENTRYPOINT ["/usr/local/bin/colab-console"]
CMD ["--host", "127.0.0.1", "--port", "4780"]

# The release workflow packages exactly the executables listed in SHA256SUMS.
FROM runtime AS release
ARG TARGETARCH
COPY --chmod=0755 dist/colab-console-linux-${TARGETARCH} /usr/local/bin/colab-console

FROM --platform=$BUILDPLATFORM node:22-bookworm-slim AS web
WORKDIR /src/web
COPY web/package.json web/pnpm-lock.yaml ./
RUN npm install -g pnpm@10 && pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm build

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/internal/webui/dist ./internal/webui/dist
ARG TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath \
    -ldflags="-s -w -X main.Version=${VERSION}" -o /out/colab-console ./cmd/colab-studio

FROM runtime
COPY --from=build /out/colab-console /usr/local/bin/colab-console
