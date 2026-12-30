# Building owlpellet into an AI agent

This page is for people whose AI agent should search and repeat recorded traffic. It shows how to connect owlpellet so that the agent knows what is new after an update, without descriptions written by hand, and which checks stay your job.

[amberowl](https://github.com/jakobkretz/amberowl), an agent for penetration tests, uses owlpellet this way: the proxy runs in a sandbox, the tools run outside of it.

## The way there

1. [Use one version everywhere](#1-use-one-version-everywhere)
2. [Start it](#2-start-it), with its certificate, in the sandbox
3. [Take the descriptions from the package](#3-take-the-descriptions-from-the-package)
4. [Check what is sent](#4-check-what-is-sent-not-what-was-asked-for)
5. [Call it from outside of the sandbox](#5-call-it-from-outside-of-the-sandbox), if your tools run there
6. Give [several agents](#several-agents) their names, add [the check](#the-check) for updates, and [save the evidence](#at-the-end-of-a-test)

## What updates itself

| New in owlpellet | What you do after the update |
| ---------------- | ---------------------------- |
| A search field or operator | Nothing |
| A function for scripts | Nothing, if scripts of your agent may send requests without a check of yours. Otherwise decide on it |
| A modification of `repeat_request` | Add one sample to a test, see [The check](#the-check) |
| Something that needs a tool of its own | Write the tool. What it may do is your decision |

## 1. Use one version everywhere

The host and the sandbox have to use the same version. Both parts come from one git tag:

```bash
# On the host
pip install "owlpellet @ git+https://github.com/jakobkretz/owlpellet.git@v0.6.1"
```

```dockerfile
# In the image: the proxy and the Python package out of the same Go module
ARG OWLPELLET_VERSION=v0.6.1
RUN mkdir -p /python \
 && go install "github.com/jakobkretz/owlpellet/cmd/owlpellet@$OWLPELLET_VERSION" \
 && cp -r "$(go env GOMODCACHE)/github.com/jakobkretz/owlpellet@$OWLPELLET_VERSION/python/owlpellet" /python/
```

Building needs Go 1.27.5 or newer. Copy the program (`/go/bin/owlpellet`) and `/python` into the final image, and name `/python` in `PYTHONPATH`. The image needs Python 3.12 or newer, and `openssl` if very old TLS servers are to be reached. Let a test compare the version in your lock file with the one in the Dockerfile; `owlpellet -version` shows the one in the image. A small script can raise them together with the tag of your image. The script must not touch the samples.

An update is then:

1. Read the changelog.
2. Run the script with the new version.
3. Run the tests. A new modification stops here until it has a sample.
4. Build the image and let the agent repeat one request in it.

## 2. Start it

In the sandbox, before the first agent begins:

```bash
owlpellet -history /data/history.db -ca /data/ca &
export OWLPELLET_HISTORY=/data/history.db
python3 -m owlpellet index &
```

1. **The proxy.** It reads no `OWLPELLET_` variable, so give it its options. The folder of `-history` has to be there. Start it again if it ever ends: the history goes on where it was.
2. **The Python side** finds the history through `OWLPELLET_HISTORY`. With another `-listen` than `127.0.0.1:48080`, set `OWLPELLET_ADDRESS` too, and with `-upstream` also `OWLPELLET_UPSTREAM`. [The guide](guide.md#python-functions) lists all variables.
3. **The index** is optional and makes searches in long histories fast. Start it again if it ends, for example because the folder of the history was not there yet.
4. **The proxy variables**, for each program of an agent, see [Several agents](#several-agents). Programs that ignore them leave no entry. If the sandbox has no other way out, you notice.
5. **The certificate.** `ca.crt` is made at the first start. Until a program trusts it, its HTTPS requests fail, and nothing in the history says why. Many programs take the file from a variable:

```bash
export SSL_CERT_FILE=/data/ca/ca.crt CURL_CA_BUNDLE=/data/ca/ca.crt
export REQUESTS_CA_BUNDLE=/data/ca/ca.crt NODE_EXTRA_CA_CERTS=/data/ca/ca.crt
```

Browsers need it in their own store. Never put `ca.key` into an image that you publish.

All programs that read the history run as the user of the proxy, because only this user may open the file.

Then try it: send one request with `curl`, without `-k`, and look for it with `list_requests()`.

## 3. Take the descriptions from the package

An agent knows only what its tools say. The texts in `owlpellet.describe` are made from the code and are always those of the installed version. They are plain text and the same on every call, so they do not disturb prompt caching.

| Function | Text |
| -------- | ---- |
| `search_language()` | How `search` is written, with all fields and operators |
| `modifications()` | What `modifications` can hold |
| `functions()` | All functions for scripts, with arguments and results |
| `everything()` | All of this, as `python -m owlpellet help` prints it |

Put them into the descriptions of your tools, and keep only your own rules beside them:

```python
from owlpellet import describe

LIST_REQUESTS = f"""List recorded HTTP requests, newest first.

{describe.search_language()}"""

REPEAT_REQUEST = f"""Send a recorded request again. What you do not name stays byte for byte the same.

`modifications` can hold:
{describe.modifications()}"""
```

Some frameworks read the description from the docstring of the function. An f-string is no docstring: set the description in the way your framework has for it. Then look at the finished description once, because some frameworks drop parts of a docstring.

For scripts that the agent writes, one sentence in the prompt is enough:

> `python3 -m owlpellet help` lists all functions for recorded traffic, with their arguments.

The command answers for the version in the sandbox, so it is right even when that is another version than outside.

## 4. Check what is sent, not what was asked for

owlpellet sends whatever it is told to. It knows no permitted targets, no secrets and no approvals. For a tool of an agent, do the steps by hand instead of calling `repeat_request`:

```python
from owlpellet import send_request, view_request
from owlpellet.backend import ProxyError
from owlpellet.message import modified


def repeat(request_id, modifications, agent=None):
    recorded = view_request(request_id)
    if problem := recorded.why_not_repeatable(new_body="body" in modifications):
        raise ProxyError(problem)
    draft = modified(recorded.request, recorded.request_raw, modifications)
    target = draft.target
    check(target, draft.request)  # yours: permitted host and port, dangerous actions
    return send_request(
        draft.request.encode(),
        host=target.host,
        port=target.port,
        is_tls=target.is_tls,
        agent=agent,  # who sends it, if you have several agents
        repeats=request_id,  # so that the history knows where it came from
    )
```

- Check `draft.target` and `draft.request`, never the `modifications`. They are what is really sent.
- A `Host` header can name another host than the target, and a request can have several. `draft.request.headers` shows only the last one, while HTTP/2 sends the first as its authority. Look at all of them in `draft.request.lines`, and decide whether you allow that.
- Headers can change what a request does, for example `X-HTTP-Method-Override: DELETE`. Give them to your check too.
- A recorded request carries its cookies and tokens along when `url` names another host. Ask before that happens.
- If the agent must not see secrets, let it write placeholders and fill them in with `draft.filled(...)` after the check. Pass the pattern of the placeholders to `modified(..., placeholders=...)`: then they stay as they are in the values of `params` and `form`, and you encode the value when you fill it in.
- A target can use such a placeholder to get the secret:
  - It can write one into a link, a cookie or a form. So fill in nothing when `recorded.request_raw` already holds one, also when it is encoded there, for example as `%7B%7B…` or, in JSON, as `\u007b\u007b…`.
  - It can use one as a name, and an agent that tests this name writes it down. So never fill in one that is the name of a field, a cookie or a header. `modified` encodes the names in `params` and `form`, if the pattern has a character that is encoded, such as `{`. Look for the others yourself: in `url` and `body`, in the names of `cookies` and `headers`, and in the paths and keys of `json`.
  - It can also ask the agent for one as a value. So bind each secret to its host, and fill it in only when `draft.target` is this host.
- Mask the answer with `response_summary(raw, mask=...)`. That masks the body only: mask the headers yourself, and also what `view_request` and the search return.
- Do not read the text of a `note` in a program: it can change. `kind` says what an entry is, and `request_complete` and `response_complete` whether a part is missing. A finding must not rest on what is missing in an answer whose `response_complete` is not `True`, or whose body is still packed. [The guide](guide.md#what-an-entry-is) explains them.
- When no answer came, the outcome has `ok` False and says why. `ProxyError` means that the call was refused or the sender failed.

Scripts that import owlpellet, or that use `curl`, do not pass this check. Only the network can hold them: let the sandbox reach nothing but the permitted targets.

## 5. Call it from outside of the sandbox

`repeat` above needs the program and the history beside it. If your tools run outside, start `python3 -m owlpellet serve` in the sandbox and talk to it over its input and output:

```python
# sandbox.py
import base64
import json
import subprocess
from dataclasses import asdict
from datetime import datetime

from owlpellet.backend import Exchange, ProxyError, RequestInfo


class Sandbox:
    def __init__(self, command):
        self._process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE)

    def call(self, method, seconds=60, **arguments):
        asked = {"id": 1, "method": method, "arguments": arguments, "seconds": seconds}
        self._process.stdin.write(json.dumps(asked).encode() + b"\n")
        self._process.stdin.flush()
        self._process.stdout.readline()  # an empty line: the call has begun
        answer = self._process.stdout.readline()
        if not answer:
            raise ProxyError("The call took too long. Start the process again")
        found = json.loads(answer)
        if "error" in found:
            raise ProxyError(found["error"])
        return found["result"]

    def view_request(self, request_id):
        found = self.call("get_exchange", request_id=request_id)
        if found is None:
            raise ProxyError(f"Request {request_id} not found")
        info = found["request"]
        info["created_at"] = datetime.fromisoformat(info["created_at"])
        found["request"] = RequestInfo(**info)
        for name in ("request_raw", "response_raw"):
            found[name] = found[name] and base64.b64decode(found[name])
        return Exchange(**found)

    def send(self, draft, **origin):
        raw = base64.b64encode(draft.request.encode()).decode()
        return self.call("replay", seconds=160, raw=raw, target=asdict(draft.target), **origin)


# sandbox = Sandbox(["docker", "exec", "-i", NAME, "python3", "-m", "owlpellet", "serve"])
# sandbox.call("wait")  # until the proxy listens
```

`modified` and your check then run outside, where no agent can change them. In `repeat`, use `sandbox.view_request(request_id)` and `sandbox.send(draft, agent=agent, repeats=request_id)`.

- One process answers one call after the other. Start several for calls at the same time.
- A call that takes longer than `seconds`, a whole number, ends the process. `replay` can take up to 150 seconds with a slow target.
- `docker exec` starts a new environment. Give it `OWLPELLET_HISTORY` and the other variables, or set them in the image.
- [The guide](guide.md#calls-from-another-program) lists all calls.

## Several agents

Let all agents of one test use the same proxy and the same history, and a new history for each test. Then every agent finds what the others have seen. Set two variables for the programs of each agent:

```bash
export http_proxy=http://scanner-1:x@127.0.0.1:48080 https_proxy=http://scanner-1:x@127.0.0.1:48080
export OWLPELLET_AGENT=scanner-1
```

- Some programs read `HTTP_PROXY`, `HTTPS_PROXY` or `ALL_PROXY` instead. Set them to the same address.
- Check that no profile of the shell sets the variables again without the name.
- Tools outside of the sandbox that use `python -m owlpellet serve` give `agent` and `repeats` with each call `replay`. Both can be left out.
- An agent that checks the work of another one looks at the entry, repeats it with your tool for that, and names both ids in its report.
- `agent` is a label, not a proof: in one sandbox each agent can use the name of another, and can change the history. Keep evidence that has to hold outside of the sandbox.
- Findings, severity and approvals are not part of owlpellet. Let your findings name the ids of the entries.

## The check

A new modification works as soon as you use the new version. This test stops the update until someone has decided on it, and proves for each one that your check sees what is sent:

```python
# test_modifications.py
from datetime import UTC, datetime

import pytest

from owlpellet.backend import RequestInfo
from owlpellet.message import MODIFICATIONS, modified, parse_request

SAMPLES = {
    "method": "DELETE",
    "url": "https://other.test/b?c=1",
    "params": {"id": "2"},
    "headers": {"Authorization": None, "X-New": "1"},
    "body": "a=2",
    "form": {"role": "admin"},
    "json": {"role": "admin"},
    "json_remove": ["role"],
    "cookies": {"sid": None},
}
HEAD = (
    b"POST /a?id=1 HTTP/1.1\r\nHost: shop.test\r\nAuthorization: x\r\nCookie: sid=1\r\n"
    b"Content-Type: application/x-www-form-urlencoded\r\n\r\n"
)
INFO = RequestInfo(
    "1", "shop.test", 443, "POST", "/a", "id=1", is_tls=True, created_at=datetime.now(UTC)
)


def test_every_modification_was_decided_on():
    assert set(SAMPLES) == set(MODIFICATIONS), "Decide on scope, approval and secrets first"


@pytest.mark.parametrize(("name", "change"), SAMPLES.items())
def test_the_check_sees_what_is_sent(name, change):
    body = b"role=user" if name == "form" else b'{"role":"user"}'
    draft = modified(INFO, HEAD + body, {name: change})
    sent = parse_request(draft.request.encode())
    assert sent == draft.request
    assert sent.headers["Host"] == draft.target.host
    assert draft.url.endswith(sent.path)
```

In your project, go one step further: call your real tool with each sample, catch what your check is told and what is sent, and compare the two. Never add samples automatically. The missing sample is the point where a person looks.

A test cannot notice when a known modification gets another meaning. The [changelog](../CHANGELOG.md) says so, so read it at each update.

## At the end of a test

The history is usually deleted with the sandbox. An id in a finding then names nothing.

- When a finding is made, save the entries it names (`view_request`), outside of the sandbox. Mask passwords, cookies and tokens before you save, in the head and in the body.
- An entry is written when its exchange ends. End the proxy with SIGTERM: it writes what is still open, for up to 10 seconds.
- A test that continues with a new history needs new ids, or an old id in a finding names another request. Start the proxy with `-first-id 1000000`, then `2000000`, and so on.

## Recorded traffic is not to be trusted

The agent reads what targets answered. A target can write instructions for the agent into a page. Mark recorded content as data in your prompt, and keep the checks above outside of the agent, where no text can talk them away.

The history also holds real passwords, cookies and tokens. Do not send it to anyone who may not see them, which includes the provider of the model if that was not agreed with the owner of the target.
