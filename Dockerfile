FROM docker.io/library/golang:1.27.4-bookworm@sha256:8c4f7ee39e95f12739404475e5be21f2be462ddeb4470eb0f88f5edbd330a375 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go test -mod=readonly -trimpath ./... \
    && CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags="-s -w" -o /byo-cli-agents .

FROM docker.io/library/debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -m 0750 -o 1000 -g 1000 /config /opt/agy /opt/claude /opt/codex
COPY --from=build /byo-cli-agents /usr/local/bin/byo-cli-agents
COPY LICENSE NOTICE /usr/local/share/licenses/byo-cli-agents/
COPY --chmod=0555 install-agy.sh /usr/local/bin/install-agy
COPY --chmod=0555 install-claude.sh /usr/local/bin/install-claude
COPY --chmod=0555 install-codex.sh /usr/local/bin/install-codex
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/byo-cli-agents"]
