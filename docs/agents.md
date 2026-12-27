# Building owlpellet into an AI agent

This page is for people whose AI agent should search and repeat recorded traffic. It shows how to connect owlpellet so that the agent knows what is new after an update, without descriptions written by hand, and which checks stay your job.

[amberowl](https://github.com/jakobkretz/amberowl), an agent for penetration tests, uses owlpellet this way: the proxy runs in a sandbox, the tools run outside of it.

## What updates itself

| New in owlpellet | What you do after the update |
| ---------------- | ---------------------------- |
| A search field or operator | Nothing |
| A function for scripts | Nothing, if scripts of your agent may send requests without a check of yours. Otherwise decide on it |
| A modification of `repeat_request` | Add one sample to a test, see [The check](#the-check) |
| Something that needs a tool of its own | Write the tool. What it may do is your decision |

## 1. Take the descriptions from the package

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

## 2. Check what is sent, not what was asked for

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
- A `Host` header can name another host than the target. Decide whether you allow that.
- Headers can change what a request does, for example `X-HTTP-Method-Override: DELETE`. Give them to your check too.
- A recorded request carries its cookies and tokens along when `url` names another host. Ask before that happens.
- If the agent must not see secrets, let it write placeholders and fill them in with `draft.filled(...)` after the check. Pass the pattern of the placeholders to `modified(..., placeholders=...)`, and mask the answer with `response_summary(raw, mask=...)`.

Scripts that import owlpellet, or that use `curl`, do not pass this check. Only the network can hold them: let the sandbox reach nothing but the permitted targets.

## Several agents

Let all agents of one test use the same proxy and the same history, and a new history for each test. Then every agent finds what the others have seen. Set two variables for the programs of each agent:

```bash
export http_proxy=http://scanner-1:x@127.0.0.1:48080 https_proxy=http://scanner-1:x@127.0.0.1:48080
export OWLPELLET_AGENT=scanner-1
```

- Some programs read `HTTP_PROXY`, `HTTPS_PROXY` or `ALL_PROXY` instead. Set them to the same address.
- Check that no profile of the shell sets the variables again without the name.
- Tools outside of the sandbox that use `python -m owlpellet serve` give `agent` and `repeats` with each call `replay`. Both can be left out.
- An agent that checks the work of another one looks at the entry, repeats it with `repeat_request`, and names both ids in its report.
- `agent` is a label, not a proof: in one sandbox each agent can use the name of another, and can change the history. Keep evidence that has to hold outside of the sandbox.
- A test that continues with a new history needs new ids, or an old id in a finding names another request. Start the proxy with `-first-id 1000000`, then `2000000`, and so on.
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
    "json": {"role": "admin"},
    "json_remove": ["role"],
    "cookies": {"sid": None},
}
RAW = (
    b"POST /a?id=1 HTTP/1.1\r\nHost: shop.test\r\nAuthorization: x\r\n"
    b'Cookie: sid=1\r\nContent-Length: 15\r\n\r\n{"role":"user"}'
)
INFO = RequestInfo(
    "1", "shop.test", 443, "POST", "/a", "id=1", is_tls=True, created_at=datetime.now(UTC)
)


def test_every_modification_was_decided_on():
    assert set(SAMPLES) == set(MODIFICATIONS), "Decide on scope, approval and secrets first"


@pytest.mark.parametrize(("name", "change"), SAMPLES.items())
def test_the_check_sees_what_is_sent(name, change):
    draft = modified(INFO, RAW, {name: change})
    sent = parse_request(draft.request.encode())
    assert sent == draft.request
    assert sent.headers["Host"] == draft.target.host
    assert draft.url.endswith(sent.path)
```

In your project, go one step further: call your real tool with each sample, catch what your check is told and what is sent, and compare the two. Never add samples automatically. The missing sample is the point where a person looks.

A test cannot notice when a known modification gets another meaning. The [changelog](../CHANGELOG.md) says so, so read it at each update.

## 3. Use one version everywhere

The host and the sandbox have to use the same version. Both parts come from one git tag:

```bash
# On the host
pip install "owlpellet @ git+https://github.com/jakobkretz/owlpellet.git@v0.3.0"
```

```dockerfile
# In the image: the proxy and the Python package out of the same Go module
ARG OWLPELLET_VERSION=v0.3.0
RUN mkdir -p /python \
 && go install "github.com/jakobkretz/owlpellet/cmd/owlpellet@$OWLPELLET_VERSION" \
 && cp -r "$(go env GOMODCACHE)/github.com/jakobkretz/owlpellet@$OWLPELLET_VERSION/python/owlpellet" /python/
```

Copy `/python` into the final image and name it in `PYTHONPATH`. Let a test compare the two versions, and a small script raise them together with the lock file and the tag of your image. The script must not touch the samples.

An update is then:

1. Read the changelog.
2. Run the script with the new version.
3. Run the tests. A new modification stops here until it has a sample.
4. Build the image and let the agent repeat one request in it.

## Recorded traffic is not to be trusted

The agent reads what targets answered. A target can write instructions for the agent into a page. Mark recorded content as data in your prompt, and keep the checks above outside of the agent, where no text can talk them away.

The history also holds real passwords, cookies and tokens. Do not send it to anyone who may not see them, which includes the provider of the model if that was not agreed with the owner of the target.
