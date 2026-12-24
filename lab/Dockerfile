# Lab image: one simulated user device running the gateway over Mnemosyne.
# Built from the repo root: docker build -f lab/Dockerfile -t msm-lab .
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -ldflags "-X main.version=lab" -o /out/memory-sharing-mcp ./cmd/memory-sharing-mcp

FROM python:3.12-slim
RUN apt-get update && apt-get install -y --no-install-recommends curl jq socat sqlite3 \
	&& rm -rf /var/lib/apt/lists/*
RUN python -m venv /opt/mnemosyne && /opt/mnemosyne/bin/pip install --no-cache-dir mnemosyne-memory==3.15.1
COPY --from=build /out/memory-sharing-mcp /usr/local/bin/
COPY lab/entrypoint.sh lab/msm-lab /usr/local/bin/
COPY lab/seeds /lab/seeds
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
