# Security

## Reporting a problem

Please report a vulnerability in owlpellet privately: open the Security page of the repository and choose "Report a vulnerability". Do not open a public issue for it.

Say which version you use (`owlpellet -version`), what an attacker can do, and how to repeat it. Do not send recorded traffic of real targets.

Only the newest version gets fixes.

## What counts

owlpellet reads traffic that an attacker may control. These are vulnerabilities:

- a target, or a page in a browser that uses the proxy, runs code, reads files or ends the proxy;
- a target makes the proxy change what it passes on, or hides later traffic from the history without a note;
- other users of the computer can read the history or `ca.key`.

These are not, because the tool needs them:

- certificates of targets are not checked, and old TLS versions and ciphers are accepted;
- there is no list of allowed targets;
- the history holds passwords and tokens as they were sent;
- whoever reaches the port of the proxy can use it. It listens on this computer only, unless `-listen` says otherwise.
