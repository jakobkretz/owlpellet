# Guide

- [Running the proxy](#running-the-proxy)
- [What is recorded](#what-is-recorded)
- [Several agents](#several-agents)
- [Cleaning up](#cleaning-up)
- [Limits](#limits)
- [What it cannot test](#what-it-cannot-test)
- [Searching](#searching)
- [The search index](#the-search-index)
- [Python functions](#python-functions)
- [Calls from another program](#calls-from-another-program)

## Running the proxy

```
owlpellet [-history FILE] [-ca FOLDER] [-listen 127.0.0.1:48080] [-upstream HOST:PORT] [-first-id N]
owlpellet send -target HOST:PORT [-tls] [-history FILE] < REQUEST
owlpellet -version
```

- `-history` is the SQLite file, `~/.owlpellet/history.db` by default. It is made when it is missing. The folder of another file has to be there.
- `-ca` is the folder with `ca.crt` and `ca.key`, `~/.owlpellet` by default. The folder and both files are made when they are missing.
- `-listen` with an address that other computers reach makes an open proxy: whoever reaches it can send requests from this computer. The proxy has no login. It logs a warning.
- `-upstream` is an HTTP proxy that all connections go out through.
- `-first-id` is the lowest id that a new entry gets, 1 by default. Give each history of one test a range of its own, such as 1000000 for the second. Then an id from an earlier history is not found, where it would otherwise name another request. Ids never go back, so a proxy started again with the same option continues.
- `send` sends exactly the bytes of its input, valid HTTP or not, records the exchange and prints the outcome as JSON. `owlpellet send -h` lists its other options.

When a target cannot be reached, the client gets status 502 and one line of text that starts with `owlpellet:` and names the reason. In the history such a request has no response.

## What is recorded

- Each request with its head and body, and its answer with the response head and body.
- An HTTP/2 request is written like HTTP/1, with its `:authority` as the first `host` line. If the client also sent a `host` field with another value, both lines are there, and a repeat sends both.
- Requests sent again, from Python or with `owlpellet send`. They have the source `replay`.
- Each WebSocket message as an entry of its own, with the protocol `websocket`.
- Bodies up to 10 MiB each. A longer body is cut in the record, and the entry's `note` says so. Response bodies are stored without the framing of chunks and unpacked (gzip, deflate, br and zstd), and the unpacked body is cut at 10 MiB too. A body that cannot be unpacked completely is stored as far as it could be, and the `note` says so.
- A request that the target makes up itself, with HTTP/2 server push, is recorded only if the client accepts such requests. The `note` says so, and the entry has no agent.
- Clients do not agree on where some answers end, for example an answer with two lengths. In the history, such an answer ends at the latest where the client sends its next request, and the `note` says that its end is not clear. If that request is for another target, the connection to the first one is closed. What the target sends after such an answer has an entry of its own.
- The interim answers to a request, such as `103 Early Hints`, get an entry of their own with a `note`, because curl can show them and Python takes one for the answer. This entry comes after the one of the real answer. It has a path, but no method and no request: these are in the entry that `part_of` names. If no real answer follows, the interim ones are recorded as the answer. With HTTP/1.1 that is also so when the client sends its next request before the real answer. For a client that sends requests without waiting for the answers, the entries after it can then be off by one. The first plain `100 Continue` is not recorded.
- With `Expect: 100-continue`, a client asks before it sends the body. If the target refuses, the entry holds the request without the body, and its `note` says so. Some clients send the body all the same, such as those written in Go. Then the body has an entry of its own with a `note`, with a path and without a method. Its `part_of` names the entry of the request.
- An entry is written when its exchange ends. A request that is still waiting, or a long stream, is not in the history until it has ended.
- When the proxy is ended with Ctrl-C or SIGTERM, or its terminal is closed, it first writes everything, also what is still open. After `kill -9`, what was open is missing, and under full load also up to about 2,500 of the newest entries. A power failure can cost the newest entries, too. The file itself stays intact.
- If the history cannot be written, for example because the disk is full, the proxy refuses new connections with status 502 and the reason, and writes a line to the log (standard error). What is under way waits until there is room again, so nothing is lost. If the proxy is ended before that, it exits with status 1 and the last entries are missing.

### What an entry is

The `note` is for people, and its text can change. A program reads these fields instead:

| `kind` | The entry is | `part_of` |
| ------ | ------------ | --------- |
| `request` | a request, with its answer if one came | none |
| `websocket` | a WebSocket message. One from the client is in `request_raw`, one from the target in `response_raw` | the request that opened the WebSocket |
| `interim` | an interim answer, such as `103 Early Hints` | the request it answers |
| `late_body` | the body of a request that the target had already refused | that request |
| `unasked` | something the target sent without a request, or a request that it made up itself | none |
| `other_protocol` | what was sent after a change to a protocol other than WebSocket | the request that asked for it |

`request_complete` and `response_complete` say whether the history has all of the request and of the answer:

- `True`: nothing is missing. That is also so when clients can see different ends, as with an odd length, and when a body is stored packed because it could not be unpacked at all, as with an unknown `Content-Encoding`. The `note` says so then. A search does not find the text of a packed body.
- `False`: a part is missing. The body was too long, the connection ended too early, only the beginning of the body could be unpacked, or only an interim answer came.
- `None`: there is none, or nobody knows where it ends.

Entries from before version 0.6.0 have no `part_of`, and `None` for both. Their `kind` goes by the method: what followed a change of protocol and what the target made up are `request` there, too, and an entry without a method has `None`. For these, only the `note` tells.

## Several agents

Agents or testers that work together can use one proxy and one history. Each gives its name in the address of the proxy:

```bash
curl -x http://scanner-1:x@127.0.0.1:48080 --cacert ~/.owlpellet/ca.crt "https://example.com/?id=1"
```

- The password does not matter, but some clients send no name without one.
- A name has up to 64 letters, digits, dots, `-` and `_`. The proxy ignores any other name and records the traffic without one.
- `repeat_request` and `send_request` take the name from `agent`, or from `OWLPELLET_AGENT`. They send nothing when the name is not allowed.
- A repeated request holds the id of the one it was made from in `repeats`. `repeats=12` finds all repeats of entry 12. To go back to the first request, follow `repeats` from entry to entry.
- `agent=scanner-1` finds the traffic of one agent, and `-agent:*` finds what has no name.
- Browsers built on Chromium send a name only when a proxy asks for it, which owlpellet never does. Their traffic has no name.
- A name is a label, not a proof. Any program that reaches the proxy can use any name.

## Cleaning up

owlpellet never deletes anything, and the history has no limit in size. Use one history for each test, with `-history` or `OWLPELLET_HISTORY`. To delete it, end the proxy, the index and all programs that read the history. Then delete the whole set of files: `history.db`, `history-index.db`, and those with `-wal` and `-shm` at the end. Without the last ones, passwords and tokens can stay behind.

When answers arrive faster than they can be stored, they wait in memory. The proxy can then use several hundred megabytes, and more with many connections. New entries go into `history.db-wal` first. When searches follow each other without a pause during a fast scan, it can grow to several hundred megabytes. With the traffic after that it shrinks to 64 MB, and it is gone when all programs have closed the history.

## Limits

- HTTP/3 (QUIC) is not supported. The proxy takes TCP connections only.
- The proxy does not check the certificate of a target, so targets with bad certificates work.
- Client certificates are not passed through the proxy.
- HTTP/2 without TLS works only inside a CONNECT tunnel. A plain request that starts with the HTTP/2 preface is refused with `400`.
- Over TLS, a request whose request line says HTTP/2 is sent as HTTP/1.1 to a target that does not speak HTTP/2. Only the version word changes, and the `note` says so. Without TLS it is always sent as HTTP/2. To repeat it with an `http://` address, change its first line and use `send_request`.
- A line that HTTP/2 cannot carry, such as a header line without a colon, is not sent over HTTP/2, and the `note` names it.
- Headers that HTTP/2 forbids (`connection`, `keep-alive`, `proxy-connection`, `transfer-encoding`, `upgrade`) are sent when a request goes over HTTP/2, so a test can see what the target does with them.
- If the target answers before it has taken the whole request or body, the `note` says how many bytes were sent.
- A request that is not complete in the record is not sent again, unless `modifications` holds a new `body`. That is so when its body was too long, when the exchange ended before all of it was sent, for example because the client or the target closed the connection, and when a client had a body for a target that could not be reached. Its `request_complete` is `False`, and the `note` says why. A request that ends within its headers, a recorded WebSocket message and an entry without a request, such as an interim answer, cannot be repeated.
- A repeated request (`repeat_request` or `owlpellet send`) that gets no answer within 30 seconds ends with an error that says so. The proxy itself has no such limit. If `owlpellet send` is ended while it waits for the answer, for example with Ctrl-C, the entry says so. If it is ended while it still connects, nothing was sent, and there may be no entry. If the history cannot be written, it says so and ends with status 1.
- For a plain HTTP request (not TLS) the proxy changes the request line from `GET http://host/path` to `GET /path` and removes any `Proxy-Connection` and `Proxy-Authorization` header, and empty lines before the request. Nothing else changes.
- owlpellet asks for no user name or password. If the address of the proxy has them, as in `http://name:password@127.0.0.1:48080`, they are not passed to the target, and only the name is recorded, see [Several agents](#several-agents). One exception: after a request whose end is not clear, or a head that comes in pieces with long pauses, what follows is passed on and recorded as it is, and its agent can be wrong. To send `Proxy-Authorization` to a target on purpose, use `send_request`.
- owlpellet has no list of allowed targets. It sends to whatever it is asked to.

## What it cannot test

owlpellet sees what clients send to it over TCP. Some tests need another tool, or a direct connection.

| Test | What owlpellet does | Use instead |
| ---- | ------------------- | ----------- |
| Race conditions | Records the requests, but cannot promise that they arrive in one packet | A tool that sends them directly |
| Smuggling that needs a pause, or an answer between two parts | Passes on what a client sends. `send` sends everything at once, on a new connection | A script that opens the connection itself, through the proxy |
| HTTP/2 attacks with odd pseudo headers, many streams or resets | Passes a client's frames on unchanged. `send` makes ordinary HTTP/2 requests only | An HTTP/2 client made for it, through the proxy |
| Sending or repeating WebSocket messages | Records them | A WebSocket client, through the proxy |
| gRPC | Passes and records it. The messages stay binary | `grpcurl`, or a decoder for the `.proto` files |
| TLS versions, ciphers and certificate of a target | Speaks TLS with the target itself, so a scanner would measure the proxy | A TLS scanner without the proxy |
| Targets that ask for a client certificate | Has none to show | A direct connection |
| Logins bound to a connection, such as NTLM | Work through the proxy, but cannot be repeated later | The client itself, through the proxy |
| HTTP/3 only, other UDP | Nothing | A direct connection |
| Apps that pin certificates, programs that ignore proxy settings | Sees no traffic it can read | Remove the pinning, or send the traffic to the proxy with a tool for it |
| Bot protection | Its TLS greeting is not that of a browser, so a target can notice it | A browser without the proxy |
| Callbacks to a server of yours | Nothing: they do not pass the proxy | A listener for them, such as interactsh |

## Searching

`search` is a list of terms. A term is a field, an operator and a value, with no space inside the term. Terms next to each other must all match. `OR`, parentheses, and `-` or `NOT` in front of a term work as well.

```
host=shop.test status>=400 -ext=js
(path:admin OR request:"api key") -status=404
time>=-30m protocol=websocket
path~^/api/v[0-9]+/
```

Put a value with spaces, parentheses or quotes into double quotes. Inside double quotes, `\"` is a quote and `\\` is a backslash.

### Fields

| Field      | Type   | Operators                      | Meaning                                                                                              |
| ---------- | ------ | ------------------------------ | ---------------------------------------------------------------------------------------------------- |
| `id`       | number | `=` `:` `!=` `>` `>=` `<` `<=` | number of the entry                                                                                  |
| `host`     | name   | `:` `=` `!=` `~`               | host name, without the port; case does not matter                                                    |
| `port`     | number | number operators               | port of the target                                                                                   |
| `scheme`   | choice | `=` `:` `!=`                   | `http` or `https`                                                                                    |
| `method`   | name   | `:` `=` `!=` `~`               | HTTP method; case does not matter                                                                    |
| `path`     | text   | `:` `=` `!=` `~`               | path of the URL, without the query; `=` is exact and case-sensitive                                  |
| `query`    | text   | `:` `=` `!=` `~`               | query of the URL, without the question mark; `=` is exact and case-sensitive                         |
| `ext`      | name   | `:` `=` `!=` `~`               | file extension of the path, without the dot; case does not matter                                    |
| `source`   | choice | `=` `:` `!=`                   | `proxy` for recorded traffic, `replay` for requests sent again                                       |
| `agent`    | name   | `:` `=` `!=` `~`               | name of the agent that sent it, see [Several agents](#several-agents); case does not matter          |
| `repeats`  | number | number operators               | id of the entry it was made from                                                                     |
| `kind`     | choice | `=` `:` `!=`                   | `request`, `websocket`, `interim`, `late_body`, `unasked` or `other_protocol`, see [What an entry is](#what-an-entry-is) |
| `part_of`  | number | number operators               | id of the request that a WebSocket message, an interim answer or a late body belongs to              |
| `protocol` | choice | `=` `:` `!=`                   | `http1`, `http2` or `websocket`                                                                      |
| `time`     | date   | `=` `!=` `>` `>=` `<` `<=`     | when the request was sent: `-30m`, `-24h` or `-7d` (units s, m, h, d, w) back from now, or an ISO time such as `2026-01-31T14:00:00Z` |
| `request`  | raw    | `:` `~`                        | the whole request, head and body                                                                     |
| `status`   | number | number operators               | status code of the response                                                                          |
| `size`     | number | number operators               | bytes of the response, head and body                                                                 |
| `duration` | number | number operators               | milliseconds until the response began                                                                |
| `response` | raw    | `:` `~`                        | the whole response, head and body                                                                    |

### Operators

- `:` contains. Case does not matter.
- `=` is. For a number, `:` means `=`.
- `!=` is not. A request without an answer matches `status!=200`.
- `~` matches a Python regular expression, for example `path~^/api/v[0-9]+/`.
- `>`, `>=`, `<` and `<=` compare numbers and times.
- `field:*` finds the entries that have the field at all. `-status:*` finds the requests that got no answer.
- A term without a field searches requests and responses for the text, for example `"internal server error"`.

### Times

- `time>=-30m` means the last 30 minutes. The units are s, m, h, d and w.
- An ISO time without a zone is UTC.
- A date alone, such as `time=2026-01-31`, means that whole day. `time<=2026-01-31` includes it, `time>2026-01-31` begins after it.
- `=` and `!=` do not work with a time counted back from now. Use `>=` or `<=`.

### Paging and Sorting

- `first` gives the number of entries, 50 by default and at most 1000.
- `end_cursor` of a page is passed as `after` to get the next page. A cursor works only with the same search and the same sort.
- `total` counts all matches. It is `None` when counting takes more than half a second.
- `sort_by` is one of `timestamp` (default), `host`, `method`, `path`, `status_code`, `response_time`, `response_size` or `source`. `sort_order` is `desc` (default) or `asc`.
- `scope_id` limits the search to a named filter made with `scope_rules`.

### Limits of the Search

- A search has at most 4000 characters, 200 terms, 10 terms that read whole requests or responses, and 30 levels of parentheses.
- `request:`, `response:` and a bare word read every body. In a long history, add `host=` or `time>=` to narrow the search first.
- A filter that cannot be read gives an error that shows how to write it. For a misspelt field or a wrong operator, it also gives a filter that works.

## The search index

`python -m owlpellet index` runs until it is ended and fills `history-index.db` beside `history.db`. The index is optional. It holds:

- a trigram index (FTS5) of the host, path, query, request and response text of each entry;
- a table of endpoints (host, port, scheme, method, path, status, count, newest) that `list_sitemap` uses for its overview.

The index only narrows a search. Every hit is compared with the entry itself, and entries that are not indexed yet are read as before. The results are the same with a current index, an old one or none. `tests/test_history_index.py` checks this.

Always read, never indexed: entries over 2 MiB, and entries with NUL bytes.

The index does not help:

- regular expressions (`~`);
- texts under 3 characters, and texts with letters that are not ASCII;
- negations (`-`, `NOT`, `!=`);
- a text that more than a quarter of the entries contain. The search then reads every entry, as before.

## Python functions

```python
from owlpellet import list_requests, repeat_request

for row in list_requests("host=shop.test method=POST", first=20).rows:
    outcome = repeat_request(row.request.id, {"body": '{"user_id": "2"}'})
    print(row.request.path, outcome.ok, outcome.request_id)
```

| Function | Returns |
| -------- | ------- |
| `list_requests(search, *, first, after, sort_by, sort_order, scope_id)` | A page with `rows`, `total`, `has_next` and `end_cursor` |
| `view_request(request_id)` | An exchange with `request`, `request_raw`, `response_raw`, `note`, `request_complete` and `response_complete` (the raw parts are `bytes`) |
| `repeat_request(request_id, modifications, *, agent)` | The outcome with `ok`, `request_id`, `error`, `elapsed_ms`, `response_raw`, `note`, `request_complete` and `response_complete` |
| `send_request(raw, *, host, port, is_tls, agent, repeats)` | The outcome of sending exactly these bytes |
| `response_summary(raw)` | Status, headers, length and the first 8192 characters of the body. A header that is there more than once, such as `Set-Cookie`, has each value on a line of its own |
| `list_sitemap(parent_id, *, scope_id, depth, page)` | A dictionary with hosts, or with what lies below `parent_id` |
| `view_sitemap_entry(entry_id)` | A dictionary with the newest requests and the names of the parameters |
| `scope_rules(action, *, allowlist, denylist, scope_id, scope_name)` | A named filter, all of them, or `None` for a delete |

A call that is refused raises `ProxyError` with the reason. [What an entry is](#what-an-entry-is) explains `request_complete` and `response_complete`. After `send_request`, a request that is short on purpose counts as complete when all of it was sent.

`python -m owlpellet help` prints all functions, modifications and search fields of the installed version. The module `owlpellet.describe` has the same texts for the tools of an AI agent; [Building owlpellet into an AI agent](agents.md) shows how to use them.

The environment says where things are. The proxy itself does not read these variables, only its options:

| Variable | Meaning | Default |
| -------- | ------- | ------- |
| `OWLPELLET_HISTORY` | the history | `~/.owlpellet/history.db` |
| `OWLPELLET_PROXY` | the program that sends | `owlpellet`, on the `PATH` |
| `OWLPELLET_ADDRESS` | where the proxy listens | `127.0.0.1:48080` |
| `OWLPELLET_UPSTREAM` | `host:port` of an HTTP proxy that `repeat_request` and `send_request` go out through | none |
| `OWLPELLET_AGENT` | the name that `repeat_request` and `send_request` record as the sender | none |

### `repeat_request`

`modifications` can have `method`, `url`, `params`, `headers`, `body`, `form`, `json`, `json_remove` and `cookies`. Each one replaces only what it names.

- Everything that is not named is sent unchanged, including odd headers, line endings and encodings.
- `params` adds, changes or removes parameters in the address, and only there. A field of a form is in the body: change it with `form`, as in `{"form": {"id": 2, "user[name]": "eve"}}`. Every other byte of the body stays. `form` needs a body with the type `application/x-www-form-urlencoded` and gives an error for any other, for example `multipart/form-data`. JSON and XML are an error with every type, because `curl -d` calls them a form, too. Give a whole new `body` then. To test whether a target also takes a form instead of JSON, set the type too: `{"body": "id=2", "headers": {"Content-Type": "application/x-www-form-urlencoded"}}`.
- `None` as a value in `params`, `form`, `headers` or `cookies` removes that entry. This sends a request without its login: `{"headers": {"Authorization": None}, "cookies": {"session": None}}`.
- Another `method` leaves the body and its headers as they are. To turn a POST into a GET without a body, use `{"method": "GET", "body": ""}`.
- A list as a value in `params` or `form` gives the name once for each entry, and `True` is written as `true`. `body` is text or `bytes`.
- `json` sets single values in a JSON body and leaves every other byte of it alone: `{"json": {"user.id": 2, "items.0.price": 1}}`. Lists count from 0, and the next free number adds an entry. An object gets what it does not have yet. Here `None` is the value `null`; to remove something, name it in `json_remove`: `["user.role"]`.
- A path with dots in a key is written as a JSON pointer: `/user.name/id`. If a key is there twice, both are changed.
- `json` gives an error when the body is no JSON, and `form` and `json` do when it is compressed. Give a whole new `body` then, for a compressed one with `"headers": {"Content-Encoding": None}`. With `body` and `form` or `json` together, the new body is changed.
- Changed `cookies` go into one `Cookie` header, also when the recorded request had several.
- A new body gets a matching `Content-Length`, unless `headers` sets `Content-Length` or `Transfer-Encoding` or removes `Content-Length`, for example to test for request smuggling. An empty body gets `Content-Length: 0` with POST, PUT and PATCH, because some servers answer 411 without it, and no length with other methods.
- A new host in `url` also sets `Host`, unless `headers` gives or removes it.

### `list_sitemap`

- Without `parent_id` it lists the hosts, with the `id` of a host or folder what lies below it. `depth` is `DIRECT` (default) or `ALL`.
- Ids are readable: `https://shop.test:443/api/` for a folder and `GET https://shop.test:443/api/orders` for an endpoint. A page has 30 entries.
- Paths that only ever answered 404 or gave no answer are left out and counted in `hidden_without_content`.

### `scope_rules`

Named filters for `scope_id` of the other functions. They change only what is shown, never what may be sent.

- `action` is `list`, `get`, `create`, `update` or `delete`.
- Patterns use glob wildcards: `*`, `?`, `[abc]`, `[a-z]` and `[!abc]`.
- A pattern with a slash is compared with host and path. Any other pattern is compared with the host. The denylist also compares the file name, so `*.gif` hides images.
- An empty allowlist allows everything. The denylist always overrides the allowlist.

## Calls from another program

`python -m owlpellet serve` reads one JSON object per line and answers each with an empty line, when the call has begun, and a line of JSON:

```
{"id": 1, "method": "list_requests", "arguments": {"filter_": "status>=500"}, "seconds": 30}
```

The answer has the same `id` and either `result` or `error`. Bytes are written in Base64. A call that takes longer than `seconds`, a whole number, ends the process, because Python cannot interrupt a regular expression. A line that is no JSON ends it too.

| Method | Arguments |
| ------ | --------- |
| `wait` | None. Waits up to 40 seconds until the proxy listens |
| `replay` | `raw`, `target` with `host`, `port` and `is_tls`, and if wanted `agent` and `repeats` |
| `list_requests` | As in Python, but the search is called `filter_` |
| `list_raw_requests` | `filter_` and `first`. The bytes of the requests, newest first; long ones are cut |
| `get_exchange` | `request_id`, as text. The result is `null` when there is no such entry |
| `existing_ids` | `request_ids`, a list of texts. The result holds those that are there |
| `sitemap`, `sitemap_entry` | As `list_sitemap` and `view_sitemap_entry` |
| `list_scopes`, `get_scope`, `create_scope`, `update_scope`, `delete_scope` | `scope_id`, `name`, `allowlist` and `denylist`, as far as they apply |

[Building owlpellet into an AI agent](agents.md#5-call-it-from-outside-of-the-sandbox) has a small client for it.
