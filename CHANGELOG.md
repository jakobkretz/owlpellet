# Changelog

Notable changes to owlpellet. While the version starts with 0, any version may change commands, functions and the tables of the history.

## 0.6.1 - 2026-12-30

- `response_complete` is `True` when a body is stored packed because it could not be unpacked at all, for example with an unknown `Content-Encoding`. Every byte of it is there. In 0.6.0 it was `False`, so a program could take all answers of such a site for cut off. The same goes for a WebSocket message, and for `request_complete` when the client sent it. When only the beginning could be unpacked, it is still `False`.
- What a server sends after the end of a body packed with `deflate` is not in the history. The `note` and `response_complete` say so now, as they did for gzip, br and zstd. A WebSocket message with more after its end is stored packed, with a `note`.
- Entries that 0.6.0 recorded keep their old value.

## 0.6.0 - 2026-12-30

Programs no longer have to read the English text of the `note`: fields say what an entry is, what it belongs to, and whether a part is missing.

### Before you update

- Update the program and the Python package together.
- An interim answer, such as `103 Early Hints`, is now stored after its request, with a larger id and a later time. Before, it came first.
- An older history gets four new columns when it is opened, which takes a moment and changes no entry. Version 0.5.1 can still read and continue it.
- If you build an `Exchange` from what `python -m owlpellet serve` returns, pass on the two new fields, as the new version of `sandbox.py` in `docs/agents.md` does. Without them, `why_not_repeatable` still reads the `note`, as before.

### New

- `kind` says what an entry is: `request`, `websocket`, `interim`, `late_body`, `unasked` or `other_protocol`. It is a field of the search, too: `kind=request` finds only requests.
- `part_of` is the id of the request that an interim answer, a late body, a WebSocket message or what followed another change of protocol belongs to. `part_of=12` finds all that belongs to entry 12.
- `request_complete` and `response_complete` of `view_request`, `repeat_request` and `send_request` say whether the history has all of the request and of the answer. They are `None` when nobody knows, or when there is none.
- `owlpellet send` prints `request_complete` and `response_complete`, too.

Texts of the `note` are the same as in 0.5.1. Each entry takes about 14 bytes more, and the speed is the same.

## 0.5.1 - 2026-12-30

Only the Python package changed. Update the program with it all the same, so that both have one version.

- Security, for programs that use `modified(..., placeholders=...)`: a placeholder in the name of a field of `params` or `form` is encoded again, as in 0.4.1. Only values can hold one. The target chooses the names, so in 0.5.0 it could call a field `{{secret:admin.password}}` and get the password when an agent tested this field. `docs/agents.md` says what else such a program has to look for.
- `form` refuses every body that can be read as JSON, and XML. Before, it refused only a body that begins with `{`. `curl -d` calls every body a form, so `[{"a": 1}]` was sent as `[{"a": 1}]&a=2`.
- When `form` refuses JSON or XML, the error also says how to send a form instead, to test whether the target takes one. For a compressed body, it says to remove `Content-Encoding` together with the new body.
- `json` also changes a body that begins with a byte order mark, as some files do. Before, it said that this is no JSON.
- `wait` of `python -m owlpellet serve` no longer takes a connection to itself for the proxy. On Linux, that could happen before the proxy listens.

## 0.5.0 - 2026-12-29

The largest release so far. The proxy is up to 1.9 times as fast, `repeat_request` can change the fields of a form, and a hostile target can no longer hide a part of its answers from the history or answer in the name of another target.

### Before you update

- Update the program and the Python package together. An older history works as it is.
- The proxy needs more memory under full load: several hundred megabytes with large answers, and more with many connections.
- After `kill -9`, more is missing than before, up to about 2,500 of the newest entries. After Ctrl-C or SIGTERM nothing is.
- `repeat_request` refuses a request when a part of it is missing in the history. `params` refuses a value that it cannot write, such as an object, and writes `True` as `true`.
- The search refuses an unknown field with a `-` in its name, such as `status-code>=500`, which found nothing before. A text such as `user-id=5` now needs double quotes.
- `scope_rules` refuses an unknown `action`. Before, `"Update"` deleted the filter.
- The history has new entries without a method and a request, for example for interim answers. They cannot be repeated.
- The test in `docs/agents.md` has a form for `form`, so copy its new version.

### New

- `repeat_request` changes the fields of a form body with `form`, for example `{"form": {"role": "admin"}}`. `params` changes only the address, so a field of the body kept its old value without a word. Both refuse values that they cannot write.

### Faster

- More requests per second, above all with larger answers. A new history has larger pages, and more entries are stored at once. An older history keeps its format. Measured over TLS with 40 connections at once on an Apple M1 Pro, the median of five runs in turns:

  | Answer | 0.4.1 | 0.5.0 | |
  |---|---|---|---|
  | 200 bytes | 39,400/s | 44,400/s | 1.1 times |
  | 2 KB | 24,900/s | 42,100/s | 1.7 times |
  | 16 KB | 9,900/s | 18,400/s | 1.9 times |
  | 128 KB | 1,370/s | 2,630/s | 1.9 times |

- Under this load, the slowest one percent of the answers of 128 KB took about 100 ms instead of 50 ms. With answers of 2 KB it was 4 ms instead of 10 ms.

### Security

- A target could leave open where its answer ends, for example with two lengths, or write headers that not all clients read. With that, it could hide a part of the answer from the history, or have all later answers of the connection recorded as a part of it. When a client used one connection to the proxy for several targets, the first one could also answer in the name of the next one, or hold up the request to it for a minute. Now nothing is left out. Such an answer ends at the latest where the client sends its next request, and the `note` says that its end is not clear. If that request is for another target, the connection to the first one is closed at once.
- A target could fill the history with requests it made up (HTTP/2 server push), and they looked like those of the client. They are left out if the client does not accept them. Otherwise they are limited, have no agent, and a `note` says what they are.
- A user name and password for the proxy no longer reach a target with a space before the colon of `Proxy-Authorization`, after a target refused a body (`Expect: 100-continue`), or after a request with chunks that cannot be read. In the last two cases, the next request also went to the wrong target before.
- When a target closes the connection, a request for another target that comes at this moment is no longer sent. Before, the client got no answer and asked again, so the other target got the request twice.

### What the history holds

- When the history cannot be written, for example because the disk is full, the proxy refuses new connections with status 502 and the reason, and keeps what it has until there is room. Before, entries were lost with only a line in the log. A proxy that ends without room exits with status 1.
- The interim answers to a request, such as `103 Early Hints`, get an entry of their own with a `note`, because curl can show them and Python takes one for the answer. If no real answer follows, they are recorded as the answer. Before, they were not in the history. The first plain `100 Continue` still is not.
- When a target refuses a request with `Expect: 100-continue`, clients written in Go send the body all the same. It now has an entry of its own. Before, it was taken for the beginning of the next request, and a next request for another target waited for a minute.
- A response that was packed more than once is unpacked. A body that cannot be unpacked completely has a `note`.
- WebSocket messages and requests that arrive in one packet have their order in the history, by time. Their ids can be in another one.
- The trailer of an answer is recorded, whatever the empty line after its head looks like. A TLS connection that could not be passed on and HTTP/2 headers that were cut have a `note`.
- For very old TLS servers the proxy starts `openssl`. An answer of theirs that was cut by Ctrl-C or a reset connection has a `note`. Before, it could look complete. `openssl` now ends with the proxy, also after SIGTERM.
- Closing the terminal ends the proxy like Ctrl-C, so what is open is recorded. What arrives while the proxy ends is only sent if it is recorded.

### Repeating and sending requests

- A request is not repeated when a part of it is missing in the history, because the client, the target or the proxy ended the exchange within it, or because the target could not be reached. The `note` says so. Before, what was there was sent as if it were all. Entries from before have such a note only when the client stopped within an HTTP/1.1 request. The other incomplete ones are still repeated as they are.
- `owlpellet send` records a request that was stopped while it waited for the answer or stored it. With more than one answer, it returns the one to the request, not the one that was complete first. When the target cannot be reached, closes the connection at once or does not take all of the body, one entry holds the whole request and the reason. Before, an HTTP/2 request could be without an entry and an error, or a part of its body was missing or in an entry of its own.
- `owlpellet send` says in the `note` when it left out spaces around the name of a header for HTTP/2. A line without a name is left out and named, too.
- A changed cookie also replaces a second one of its name, and a changed header also the lines it goes on in. Before, the old value was sent along.
- `response_summary` shows each value of a header that is there more than once, one per line. Before, it showed only the last `Set-Cookie`.
- `modified(..., placeholders=...)` also keeps a placeholder in a new name of `params` and `form`. Encoded text in the recorded request that is the same as a new placeholder stays encoded. Before, it was filled in, too. Recorded text that is not encoded can still look like one, see `docs/agents.md`.

### Connections

- An answer with `Transfer-Encoding: identity` and a length ends with this length. Before, `repeat_request` waited for more until its time was over.
- A slow client that stops sending gets the whole answer.
- One failed TLS handshake no longer makes all later connections to a target use HTTP/1.1, unless the target refused the TLS version or the ciphers, or did not answer with TLS.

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
