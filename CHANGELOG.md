# Changelog

Notable changes to owlpellet. While the version starts with 0, any version may change commands, functions and the tables of the history.

## Unreleased

- Faster: 1.5 to 2 times as many requests per second, and searches during a scan take about half as long. A new history has larger pages; an older one keeps its format and works as it is. In exchange, more is missing after `kill -9` under full load, up to about 2,500 of the newest entries. After Ctrl-C or SIGTERM nothing is.
- `repeat_request` changes the fields of a form body with `form`. `params` changes only the address, so a field of the body kept its old value without a word. `params` and `form` refuse values that they cannot write, such as an object, and write `True` as `true`.
- When the history cannot be written, for example because the disk is full, the proxy refuses new connections with status 502 and the reason, and keeps what it has until there is room. Before, entries were lost with only a line in the log. A proxy that ends without room exits with status 1.
- `owlpellet send` records a request that was stopped while it waited for the answer or stored it. With more than one answer, it returns the one to the request, not the one that was complete first. When the target cannot be reached or closes the connection at once, one entry holds the whole request and the reason. Before, an HTTP/2 request could be without an entry and an error, or its body in an entry of its own.
- A request is not repeated when a part of it is missing in the history, because the client, the target or the proxy ended the exchange within it, or because the target could not be reached. The `note` says so. Before, what was there was sent as if it were all.
- `response_summary` shows each value of a header that is there more than once, one per line. Before, it showed only the last `Set-Cookie`.
- A changed cookie also replaces a second one of its name, and a changed header also the lines it goes on in. Before, the old value was sent along.
- The search refuses an unknown field with a `-` in its name, such as `status-code>=500`, which found nothing before. A text such as `user-id=5` now needs double quotes.
- `scope_rules` refuses an unknown `action`. Before, `"Update"` deleted the filter.
- WebSocket messages and requests that arrive in one packet keep their order in the history.
- A response that was packed more than once is unpacked. A body that cannot be unpacked completely has a `note`.
- Security: a target could fill the history with requests it made up (HTTP/2 server push), and they looked like those of the client. They are left out if the client does not accept them. Otherwise they are limited, have no agent, and a `note` says what they are.
- Security: a target could leave open where its answer ends, for example with two lengths, or write headers that not all clients read. With that, it could hide a part of the answer from the history, or have all later answers of the connection recorded as a part of it. When a client used one connection to the proxy for several targets, it could also answer in the name of the next target, or hold up the next request for a minute. Now nothing is left out. Such an answer ends at the latest where the client sends its next request, and the `note` says that its end is not clear. If that request is for another target, the connection to the first one is closed at once.
- An interim answer such as `103 Early Hints` gets an entry of its own with a `note`, because curl can show it and Python takes it for the answer. If no real answer follows, it is recorded as the answer. Before, it was not in the history. The first plain `100 Continue` still is not.
- When a target closed the connection of a client that used it for several targets, a request for the next one could still be sent. The client got no answer and asked again, so that target got the request twice.
- An answer with `Transfer-Encoding: identity` and a length ends with this length. Before, `repeat_request` waited for more until its time was over.
- `modified(..., placeholders=...)` keeps placeholders only in the new names and values of `params` and `form`. Before, recorded text that looked like one was filled in, too, and one in a name was not.
- For very old TLS servers the proxy starts `openssl`. After Ctrl-C or a reset connection, a part of their answer could look like all of it. After SIGTERM, `openssl` went on without the proxy.
- One failed TLS handshake no longer makes all later connections to a target use HTTP/1.1.
- Security: a user name and password for the proxy could still reach a target, with a space before the colon of `Proxy-Authorization`, after a target had refused a body (`Expect: 100-continue`), or after a request with chunks that cannot be read. In the last two cases, the next request also went to the wrong target.
- Closing the terminal ends the proxy like Ctrl-C, so what is open is recorded. What arrives while the proxy ends is only sent if it is recorded.
- `owlpellet send` says in the `note` when it left out spaces around the name of a header for HTTP/2. A line without a name is left out and named, too.
- A slow client that stops sending gets the whole answer. The trailer of an answer is recorded, whatever the empty line after its head looks like. A TLS connection that could not be passed on and HTTP/2 headers that were cut have a `note`.

## 0.4.1 - 2026-12-27

- A request whose target sent only an interim answer, such as `100 Continue`, is recorded without a response. Before, it had the status 0, `-status:*` did not find it, and `repeat_request` gave no `error`.
- When the `:authority` and the `host` field of an HTTP/2 request differ, both are recorded, and a repeat sends both. Before, the `:authority` was lost. A check of the target has to look at all `Host` lines, see `docs/agents.md`.
- `docs/agents.md` shows the whole way from the installation to saved evidence, with a small client for tools outside of the sandbox. The guide lists all calls of `python -m owlpellet serve`.

## 0.4.0 - 2026-12-27

- `-first-id` sets the lowest id of new entries, so that several histories of one test have different ids.
- The folder of `-ca` is made when it is missing. Before, the proxy ended with an error.

## 0.3.0 - 2026-12-27

- Several agents can share one history. An agent gives its name in the address of the proxy, as in `http://scanner-1:x@127.0.0.1:48080`, or in `OWLPELLET_AGENT`. Requests have `agent` and `repeats`, the id of the request they were made from, and the search knows both fields. `repeat_request`, `send_request`, `owlpellet send` and the call `replay` take them. Older histories work as they are. Update the program and the Python package together, and the host together with the sandbox: older parts do not know the new fields.
- Security: a user name and password in the address of the proxy were sent to the target and recorded, as `Proxy-Authorization`, with requests without TLS. They were also recorded when a tunnel could not be opened or read. Now they are left out, and only a user name that fits an agent is recorded, as `agent`. Histories from before can still hold them.
- The guide says how to delete a history.
- `repeat_request` can set single values in a JSON body with `json` and remove them with `json_remove`. The rest of the body stays byte for byte.

## 0.2.0 - 2026-12-24

- `python -m owlpellet help` and the module `owlpellet.describe` say what the installed version can do, as text for the tools of an AI agent. `docs/agents.md` shows how to build owlpellet into one.
- `repeat_request` can change the `method`, and `None` as a value removes a header, parameter or cookie. Before, `None` was sent as the text "None".
- A POST, PUT or PATCH whose body was emptied is sent with `Content-Length: 0`. Some servers answered 411 without it.

## 0.1.0 - 2026-12-24

First version, split out of [amberowl](https://github.com/jakobkretz/amberowl).

- Records HTTP/1.1, HTTP/2, gRPC and WebSocket, with and without TLS, and passes every byte on as it came.
- Search language, search index, sitemap and exact repeats from Python.
- The history and the certificate authority are in `~/.owlpellet` unless `-history` and `-ca` say otherwise.
- About half as many again new HTTPS connections per second as in amberowl: Go starts TLS with X25519 instead of P-384, clients can resume, and less memory is cleaned up.
- `owlpellet -version`, and a warning when other computers can reach the proxy.
