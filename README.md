# owlpellet

A recording HTTP proxy for security testing. It passes traffic on byte for byte, writes a copy into a SQLite file, and lets you search that file and send requests again.

An owl pellet holds what the owl ate, intact, and is taken apart to see it. owlpellet does that with traffic.

- **Exact.** Odd headers, broken requests and unusual framing reach the target as they were sent, apart from one small change to plain HTTP requests that the guide describes. The proxy takes apart only a copy.
- **Complete.** HTTP/1.1, HTTP/2, gRPC and WebSocket, with and without TLS.
- **Searchable.** A small search language over the whole history: `host=shop.test status>=400 -ext=js`.
- **Explains itself to AI agents.** The package has the text for an agent's tools, made from the code, so a new version brings its new functions along. See [Building owlpellet into an AI agent](docs/agents.md).
- **Made for several agents.** They share one history. Each entry can name the agent that sent it, and a repeat names its original: `agent=scanner-1`, `repeats=12`.
- **Repeatable.** Send a recorded request again with one parameter, form field or JSON field changed, another method or no login, and everything else untouched, or send any bytes you like.

owlpellet was written for [amberowl](https://github.com/jakobkretz/amberowl), an AI pentesting tool. It is young: the first version is from December 2026, and names and tables may still change.

> [!WARNING]
> Test only systems you may test. The history holds real passwords, cookies and tokens, so treat it like a password file. The proxy does not check the certificates of targets, so do not use it for everyday browsing.

## Install

It has two parts: the proxy, one Go program, and a Python package for searching and repeating, which needs only the standard library. It runs on Linux and macOS.

```bash
go install github.com/jakobkretz/owlpellet/cmd/owlpellet@latest
```

```bash
pip install "git+https://github.com/jakobkretz/owlpellet.git"
```

The proxy needs Go 1.27.5 or newer to build, the package Python 3.12 or newer. Very old TLS servers are reached with the `openssl` program, if there is one.

## Use

Start the proxy:

```bash
owlpellet
```

It listens on `127.0.0.1:48080`. The history and the certificate authority go into `~/.owlpellet`.

Send something through it:

```bash
curl -x http://127.0.0.1:48080 --cacert ~/.owlpellet/ca.crt "https://example.com/?id=1"
```

Search and repeat it:

```python
from owlpellet import list_requests, repeat_request, view_request

page = list_requests("host=example.com status=200")
number = page.rows[0].request.id
print(view_request(number).request_raw)

outcome = repeat_request(number, {"params": {"id": "2"}})
print(outcome.ok, outcome.response_raw)
```

The [guide](docs/guide.md) has the whole search language, all functions, the limits, and [what to use for tests that do not fit](docs/guide.md#what-it-cannot-test).

## The certificate authority

To read TLS, the proxy signs certificates with its own authority, `ca.crt` and `ca.key` in `~/.owlpellet`, or in the `-ca` folder. They are made at the first start. Whoever has `ca.key` can read the traffic of every client that trusts `ca.crt`. Trust it only in the browser profile or program you test with, not in the whole system, and never share the key.

## Development

| Folder | Holds |
| ------ | ----- |
| `cmd/owlpellet` | The start of the program and its options |
| `internal/proxy` | The proxy, the recording and `send` |
| `python/owlpellet` | The Python package |
| `tests` | The Python tests, some with a real proxy. The Go tests are beside the Go code |
| `benchmarks` | The comparison with mitmproxy |

```bash
go test -race ./...
```

```bash
uv run pytest
```

`python -m benchmarks.proxy_bench --image IMAGE` compares owlpellet with a direct connection and with mitmproxy. It needs Docker and an image that has Python, mitmproxy and openssl.

What changed is in the [changelog](CHANGELOG.md). Report a security problem as [SECURITY.md](SECURITY.md) says.

## Licence

Apache License 2.0, see [LICENSE](LICENSE) and [NOTICE](NOTICE). The licences of the Go modules in the program are in [THIRD_PARTY_LICENSES.txt](THIRD_PARTY_LICENSES.txt).
