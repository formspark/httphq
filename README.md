<p align="center">
   <img width="64" src="public/logo.svg" alt="httphq logo">
</p>

<h1 align="center">httphq</h1>

<p align="center">
    https://httphq.com
</p>

<p align="center">
    Generate custom endpoints to capture and inspect HTTP requests.
</p>

<p align="center">
    Sponsored by <a href="https://formspark.io">Formspark</a>, the simple & powerful form solution for developers.
</p>

## CI

[![test](https://github.com/formspark/httphq/actions/workflows/test.yml/badge.svg)](https://github.com/formspark/httphq/actions/workflows/test.yml) [![release](https://github.com/formspark/httphq/actions/workflows/release.yml/badge.svg)](https://github.com/formspark/httphq/actions/workflows/release.yml)

## Docs

[API](docs/api.md) · [Scripts](docs/scripts.md)

## Configuration

httphq is configured entirely through environment variables.

| Variable          | Required | Default       | Secret | Notes                                                                                                                    |
| ----------------- | -------- | ------------- | ------ | ------------------------------------------------------------------------------------------------------------------------ |
| `APPLICATION_ENV` | no       | `development` | no     | Set to `production` to bind all interfaces, raise the rate limit, and default logging to `info`.                         |
| `LOG_LEVEL`       | no       | env-dependent | no     | Overrides the log level: `debug`, `info`, `warn`, or `error`.                                                            |
| `PLATFORM`        | no       | `direct`      | no     | The hosting platform in front of httphq. Selects which header the real client IP is read from (see below).               |
| `PORT`            | no       | `8080`        | no     | The port to listen on, from 1 to 65535. The image exposes 8080.                                                          |
| `DATABASE_PATH`   | no       | `local.db`    | no     | SQLite filename. The parent directory must exist and allow writes. Use an ephemeral mount to preserve capture retention. |

For a read-only container filesystem, mount an ephemeral writable directory at
`/data`, set `DATABASE_PATH=/data/local.db`, and set `TMPDIR=/data`. The process
user must own the directory. SQLite stores its database, WAL, SHM and temporary
files there. Do not mount over `/app`, which holds the binary and assets.

### `PLATFORM`

httphq derives the client IP (used for rate limiting and shown on captured
requests) from the header your hosting platform sets. Declare your platform
and httphq picks the right strategy:

| `PLATFORM`       | Client IP source                                                         |
| ---------------- | ------------------------------------------------------------------------ |
| unset / `direct` | The TCP connection peer (no proxy).                                      |
| `cloudflare`     | `CF-Connecting-IP` header.                                               |
| `fly`            | `Fly-Client-IP` header.                                                  |
| `heroku`         | Rightmost `X-Forwarded-For`, the entry the Heroku router appends.        |
| `render`         | `CF-Connecting-IP` header: Render serves through Cloudflare.             |
| `proxy`          | Rightmost `X-Forwarded-For`, for exactly one reverse proxy that appends. |

The client writes any `X-Forwarded-For` it likes and each hop appends to it, so
the leftmost entry is never read. `proxy` assumes exactly one hop in front of
httphq, such as nginx with `$proxy_add_x_forwarded_for`, Traefik or
ingress-nginx: a second one makes its own address the rightmost entry, and
every visitor shares it. A header value that is not an address falls back to
the TCP connection peer.

An unrecognised value falls back to `direct`.

Declaring the platform also strips its vendor-specific headers (e.g.
Cloudflare's `Cf-*`, for `cloudflare` and `render`) from captured requests, so
users inspect their own traffic without the noise of whatever provider sits in
front of httphq.

> **Security note.** Setting `PLATFORM` trusts that platform's client-IP
> header unconditionally: httphq cannot tell a real platform header from one
> a client forged. You must ensure inbound traffic cannot reach httphq
> bypassing the platform (e.g. lock your origin to the platform's IP ranges),
> or a client can spoof its IP and evade rate limiting. Conversely, if you run
> behind a proxy but leave `PLATFORM` unset, every request appears to come
> from the proxy and rate limiting becomes global.

## License

[MIT](https://opensource.org/licenses/MIT)
