# Security model

Fridolin permits allowed WhatsApp senders to initiate local agent runs. Treat
messages, model output and files written by brains as untrusted input. The
[README security section](../README.md#security) describes the operational
boundaries; [Privacy](../PRIVACY.md) inventories stored data and external services.

With the macOS sandbox enabled, each run receives an explicit filesystem policy
protecting bridge state, other brains and helper executables. Path approval,
per-run authorization, filtered environments and process supervision supplement
that policy. They do not make arbitrary agent instructions harmless or stop data
already available to an allowed tool from being sent to its service.

In the `fridolin-core` container each run is sandboxed with bubblewrap: a user,
mount and PID namespace of its own in which only the brain's folder, state and
media inbox are writable, the system is read-only, and nothing else of the data
volume (other brains, `bridge.db`, secrets, config, tokens) is mounted. The
container itself runs without capabilities, with a seccomp profile that allows
only the namespaces bubblewrap needs beyond Docker's defaults
([CORE.md](CORE.md#the-brains-sandbox-in-the-container)).

A bare Linux install has no equivalent per-brain sandbox. Brains run with the
bridge's user rights and can read bridge tokens, pairing state and other brain
data. A dedicated OS user limits exposure to the rest of the system; it does not
isolate brains from the bridge. Disabling the macOS or container sandbox has the
same broad consequence.

**Repositories go to a node only after you say so.** Before the core hands a
repository to a node it never handed it to (a clone, an instance start, a move,
a failover), the owner is asked once in WhatsApp; a no keeps it off that node,
a lockdown approves nothing new, and the pairs can be listed and revoked
([NODES.md](NODES.md#repositories-and-nodes)).

**FrIDE instances without a VM are weaker isolation.** A node the owner marks
for it (`fridolin node fride host setup --native` on the node, the owner's
approval of `fride_host` with `native` on the core, and the node listed in an
instance's `native_nodes`) runs an instance as a native FrIDE with no VM: the
network allowlist is not enforced, there is no memory limit, and the instance's
agents run any command as a dedicated non-root user of the machine. It is never
on by default and cannot be switched on by the node alone
([NODES.md](NODES.md#fride-instances-without-a-vm)).

**Instance work on a node's own FrIDE drops the instance's isolation.** An
instance whose `companion_nodes` lists a node lets its work, when no instance
host can take it, run in that node's own FrIDE: no sandbox, no network
allowlist, and the node's own git identity instead of the instance's. Only the
owner's config switches it on, per instance; the node policy and the repository
approvals still apply ([NODES.md](NODES.md#instance-work-on-a-nodes-own-fride)).

The OpenAI and ElevenLabs keys of Fridolin's connections never leave the
bridge ([CONNECTIONS.md](CONNECTIONS.md)). Site modules and brains ask the
bridge, which checks what each declared or was granted and its monthly budget,
and calls the provider itself. The keys are not in `config.json`, a child's
environment, a log, the audit log or a dashboard answer, and a provider's error
is scrubbed of key-like text before it is passed on. They are files in the data
dir, so they are as safe as the data dir: where brains or the site run without a
sandbox, they can read them.

On the tailnet (`core.tailnet`) the dashboard always requires its token or a
session; the caller's tailnet identity is logged and audited but is not
authentication by itself.

Irreversible steps (submitting, sending to third parties, paying, deleting,
publishing) are asked for with a WhatsApp poll that only the numbers in
`allowed_numbers` can answer, and every run's prompt requires it. The
bridge enforces what goes through its own tools (risk levels from the
skills the owner approved, approval ids on irreversible tools, lockdown,
rate limits) and records it in an audit log without tool arguments; it
cannot stop a brain's shell from acting without asking, which is the
sandbox's and the prompt's part. See
[Skills, risk and approvals](BRAINS.md#skills-risk-and-approvals).

Provider approval and OS sandboxing are separate controls. Without the provider's
skip-permissions option, tools requiring approval are denied in noninteractive
runs while permitted tools can still run. See the exact settings and defaults in
[Configuration](CONFIGURATION.md); an omitted setting is not a recommendation to
weaken it.

The dashboard checks Host/Origin and authentication; mutations also require its
custom header and JSON content type. Script and brain APIs have their own token
scopes. Keep tokens, SQLite pairing state, provider credentials and backup secrets
out of source control and diagnostics. Report vulnerabilities through the
[private reporting procedure](../SECURITY.md).
