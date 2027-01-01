# Panelarr server

The core of [Panelarr](https://github.com/panelarr), a self-hosted, *arr*-style app for curating, downloading, managing and reading manga, manhwa, manhua and comics, with real multi-user support.

The server owns users and their libraries, works and the sources matched to them, chapters, downloads and the job queue. It serves the REST API that the Panelarr web app (and any other client) uses. Metadata comes from the Panelarr metadata service; sources come from optional, out-of-process source plugins.

> **Status:** early development. The first version is being built in slices; see [PROGRESS.md](PROGRESS.md). Nothing is released yet.

## Quick start (from source)

You need Go (the version in `go.mod`) and a PostgreSQL database.

```sh
make setup build
export PANELARR_DB='postgres://panelarr:secret@localhost:5432/panelarr?sslmode=disable'
./bin/panelarr serve
curl http://localhost:8900/api/v1/system/info
```

The server migrates its database on start. On first use, create the admin account with the [setup code](docs/configuration.md#first-run-setup) the server logged when it started:

```sh
curl -X POST http://localhost:8900/api/v1/setup/admin \
  -H 'Content-Type: application/json' \
  -d '{"setup_code":"<code from the log>","username":"admin","password":"choose a good one"}'
```

## Container image

Releases publish `panelarr/server` (linux/amd64, linux/arm64): non-root, port 8900, volumes `/config` (the encryption key for stored secrets, caches; back it up with the database) and `/data` (the default library), with a built-in health check.

```sh
docker run -d --name panelarr -p 8900:8900 \
  -e PANELARR_DB='postgres://panelarr:secret@db:5432/panelarr' \
  -e PANELARR_META_URL='http://meta:8901' -e PANELARR_META_KEY='…' \
  -v panelarr-config:/config -v panelarr-data:/data panelarr/server
```

The library needs the Panelarr metadata service and PostgreSQL next to it. To build the image from source, `make docker` (it passes the sibling `meta` and `source-api` clones as build contexts until those modules are published, and the web app from `../web/dist` when built).

## Configuration

Startup settings come from `PANELARR_*` environment variables or flags; everything else is managed in the app. See [docs/configuration.md](docs/configuration.md).

| Variable | Default | |
|---|---|---|
| `PANELARR_DB` | (required) | PostgreSQL URL |
| `PANELARR_LISTEN` | `:8900` | HTTP listen address |
| `PANELARR_CONFIG` | user config dir | the server's own files (`/config` in containers) |
| `PANELARR_DATA` | `<config>/data` | default library location (`/data` in containers) |
| `PANELARR_BASE_URL` | | public URL |
| `PANELARR_LOG_FORMAT` / `PANELARR_LOG_LEVEL` | `json` / `info` | logging |
| `PANELARR_SECRET_KEY` | key file in config | encrypts stored secrets |
| `PANELARR_SETUP_CODE` | (made at start) | the [first-run setup code](docs/configuration.md#first-run-setup) |
| `PANELARR_META_URL` / `PANELARR_META_KEY` | (wizard) | the metadata service, if not connected in the app |
| `PANELARR_TRUSTED_PROXIES` | private networks | reverse proxies allowed to set `X-Forwarded-For` |
| `PANELARR_MCP_ENABLED` | `false` | the [MCP endpoint](docs/mcp.md) for AI assistants at `/mcp` |
| `PANELARR_METRICS_ENABLED` / `PANELARR_METRICS_LISTEN` | off | Prometheus metrics, on a separate listener or behind a `metrics:read` key |

## Docs

- [API](docs/api.md): the public REST API ([`api/openapi.yaml`](api/openapi.yaml))
- [Configuration](docs/configuration.md): settings, logs, health, migrations
- [AI assistants (MCP)](docs/mcp.md): turning on `/mcp` and connecting Claude
- [Works and matching](docs/matching.md): one work per actual work, matched to the sources
- [Updating the library](docs/updates.md): which works are checked for new chapters and when, and following or cancelling an update
- [Expressions](docs/expressions.md): conditions as text, for library views and updates
- [Joining works](docs/joining.md): what happens when two works turn out to be one
- [Reader API](docs/reader.md): pages, progress, settings
- [Downloads and storage](docs/downloads.md): CBZ files in a shared library, local or S3
- [Importing a library](docs/import.md): Suwayomi and Mihon backups, and lists of titles
- [Architecture](docs/architecture.md): how the code is laid out
- [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md) · [Code of conduct](CODE_OF_CONDUCT.md)

## Licence

[GPL-3.0-or-later](LICENSE).
