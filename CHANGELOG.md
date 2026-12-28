# Changelog

Notable changes to owlpellet. While the version starts with 0, any version may change commands, functions and the tables of the history.

## Unreleased

- `repeat_request` changes the fields of a form body with `form`. `params` changes only the address, so a field of the body kept its old value without a word. `params` and `form` refuse values that they cannot write, such as an object.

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
