# syntax=docker/dockerfile:1

FROM golang:1.26-bookworm AS build
WORKDIR /src
ENV GOTOOLCHAIN=auto
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/tgdl ./cmd/tgdl

FROM python:3.12-slim-bookworm AS runtime
ARG TARGETARCH
ARG UMD_VERSION=26.8.0
ENV DEBIAN_FRONTEND=noninteractive PIP_NO_CACHE_DIR=1 PIP_BREAK_SYSTEM_PACKAGES=1
RUN ( [ -f /etc/apt/sources.list.d/debian.sources ] && sed -i 's/Components: main/Components: main non-free non-free-firmware/' /etc/apt/sources.list.d/debian.sources || true ) \
    && apt-get update && apt-get install -y --no-install-recommends \
       ca-certificates ffmpeg aria2 unzip unrar p7zip-full tar gzip bzip2 xz-utils nodejs npm poppler-utils \
    && rm -rf /var/lib/apt/lists/*
RUN pip install gallery-dl cyberdrop-dl-patched
RUN case "${TARGETARCH}" in \
      amd64) UMD_SHA256="ad799af3e38ed0eb4d2947887840f8018b13c63f1f238cfd6d90e646efe29605" ;; \
      arm64) UMD_SHA256="293e57f5162eaa2d263e699f8c9b307f9e64a0468b88b4328ff341aab880c2ec" ;; \
      *) echo "unsupported arch: ${TARGETARCH}" && exit 1 ;; \
    esac \
    && python3 -c "import urllib.request; urllib.request.urlretrieve('https://github.com/vegidio/umd/releases/download/${UMD_VERSION}/umd-cli_linux_${TARGETARCH}.zip', '/tmp/umd.zip')" \
    && echo "${UMD_SHA256}  /tmp/umd.zip" | sha256sum -c - \
    && unzip -j /tmp/umd.zip umd-dl -d /usr/local/bin \
    && chmod 0755 /usr/local/bin/umd-dl \
    && rm -f /tmp/umd.zip

RUN useradd -m -u 1000 botuser
WORKDIR /app
COPY --from=build /out/tgdl /usr/local/bin/tgdl
COPY scraper ./scraper
RUN cd scraper && npm ci --omit=dev && mkdir -p /app/data /app/auth /app/logs && chown -R botuser:botuser /app
USER botuser
VOLUME ["/app/data", "/app/auth", "/app/logs"]
ENTRYPOINT ["tgdl"]
