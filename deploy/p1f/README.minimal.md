# P1F minimal Feishu runtime

This target supports one text-only Feishu command path, an optional
OpenAI-compatible chat-completions endpoint, and eight in-memory context
rounds. It can request only versioned allowlisted semantic actions from the
local `p1f-hwsvc` Unix socket.

Set `model.mode` to `disabled` to validate Feishu without model credentials.
`/ping` replies with `P1F online`; every other accepted text message replies
with `飞书连接正常；模型尚未配置。`. Disabled replies still use the durable
outbox and deterministic delivery UUID, but they are not stored in session
history and are never reported as model output. Omitted `model.mode` retains
the existing `openai_compatible` behavior and requires `api_base`, `api_key`
and `name`.

For model-backed operation, set `model.stream=true`. The minimal runtime then
requests OpenAI-compatible SSE (`stream:true` and `Accept: text/event-stream`),
adds the configured best-effort Feishu reaction to the inbound message, sends
one interactive `thinking_text` card, and patches that same card with the
accumulated answer. Card updates are rate-limited by
`model.stream_update_millis` (clamped to 500–5000 ms). If reaction permission,
card creation, SSE, or card patching is unavailable, the durable outbox keeps
the answer and falls back to a single ordinary text message.

When the model selects hardware behavior it must return exactly
`P1F_ACTION:<action>`. Candidate directive bytes are not streamed to Feishu.
PicoClaw validates the fixed allowlist, binds a deterministic request ID to the
durable Feishu message ID, supplies a short deadline and the last observed
hwsvc generation, and displays only the bound hwsvc result. Normal text answers
retain the existing SSE streaming behavior. The model cannot provide MI, I2C,
GPIO, motor, audio or file-system parameters.

`device-status` is the only whole-device observation action. It does not send
an `action.v1` request. PicoClaw opens the configured Unix socket separately for
the exact literal commands `network.status`, `vision.status`, `motor.status`
and `audio.status`, rejects duplicate keys and inconsistent protocol state,
then renders a deterministic summary. A malformed or unavailable component is
reported as unavailable; identity-unknown motors, unverified direction mapping
and unconfigured audio are never upgraded to ready. The model and user cannot
select another status command or attach arguments.

The durable outbox also records the companion transition for hardware work:
`interpreting -> action intent -> bound action result -> responding`. The
intent is fsynced before the Unix-socket request and the bound hwsvc result is
fsynced before the Feishu reply. Recovery never calls the model again for a
stored intent. A transport failure with an uncertain hardware outcome becomes
a durable, user-visible failure and is not automatically retried. This keeps a
single Feishu message from repeating a physical action after process restart.
On runtime shutdown PicoClaw cancels in-flight network waits and issues a
bounded `stop-all` before the launcher stops `p1f-hwsvc`.

Hardware client fields are optional and default to:

```json
{
  "hardware": {
    "socket_path": "/var/run/p1f-hwsvc.sock",
    "action_timeout_millis": 15000
  }
}
```

Example model fields:

```json
{
  "feishu": {
    "thinking_text": "👀 已读，正在思考…",
    "reaction_emoji": "THUMBSUP"
  },
  "model": {
    "mode": "openai_compatible",
    "api_base": "https://provider.example/v1",
    "api_key": "file-env://P1F_DEVICE_STATE_DIR/secrets/model_api_key",
    "name": "provider-model-name",
    "stream": true,
    "stream_update_millis": 1000
  }
}
```

The reaction is a visible acknowledgement, not a human read receipt. The
thinking card is the authoritative user-visible processing state. Only the
final answer is committed to session history; partial chunks and message text
are not written to normal logs.

The optional companion.voice block adds one local voice turn without
changing the Feishu event path. -companion-voice-once runs a fixed sequence: a
bounded low-volume cue, an eight-second ADC WAV capture, a separate KWS process,
an OpenAI-compatible /audio/transcriptions request, one chat completion, the
existing semantic-action resolver, a bounded /audio/speech WAV request, and
playback through the same C13 audio probe. Speech text is capped at 160 runes;
the WAV must be mono 16-bit PCM, at most 12 seconds and about 1.15 MiB, and is
published only at /tmp/p1f-companion-response.wav. The cue is retried at most three times.
The capture is a single regular file of at most 1 MiB and is deleted on every
exit. ADC capture and KWS remain separate OS processes because the C13 IPU
shuts down when both runtimes are opened in one process lineage. A no-wake
result exits successfully with wake_detected=false and does not call
transcription or the chat model. Live positive wake/transcription acceptance
remains a later human-assisted board check; host tests cover the complete
positive cloud turn.

The normal companion observation loop now owns the complete local visual
sequence. Each poll issues the internal-only `person-follow-bounded` hwsvc
action, reads the resulting completed cold `vision.status`, and calls the exact
`owner.identify` command only when one unambiguous person is present. The
follow action is not model-selectable. A verified owner starts one arrival
cycle and one greeting; duplicate observations do not replay it. When
`companion.voice` is configured, the greeting first uses the bounded Chinese
TTS player and `greeting_text`. If synthesis or playback fails, it falls
back to the low-volume local cue so owner arrival never waits indefinitely on
the cloud. Without voice configuration, the cue remains the greeting. A
verified visitor ends the owner cycle immediately, while no-face or uncertain
results use a 10-second leave grace so a single dropped frame does not close
the voice window or create a new arrival. The loop stores no photos, crops, or
continuous video.

When both `companion` and `companion.voice` are enabled, the normal service
starts a bounded voice runtime. It opens a capture window only after a verified
owner has been greeted and the behavior state is `waiting-wake` with the
network online. Visitor, uncertain, offline, muted, manually paused, fault,
and stopping states keep the runtime dormant. Owner departure, network loss, or
shutdown cancels an active capture, KWS, transcription, or model request
through its context. Successful no-wake windows wait
`listen_interval_seconds` before trying again. Failures use exponential
backoff from `failure_backoff_seconds` through
`max_failure_backoff_seconds`. The one-shot flag remains available as a
separate diagnostic path.

The product default wake phrase is `你好小派`. The bundled C13 SDK
help/call model still recognizes only `呼叫手机` and `救命救命`, so the
example explicitly keeps `wake_phrase` set to `呼叫手机` as a diagnostic
override until a matching `你好小派` KWS model is supplied.

When companion mode is enabled, a local Unix control socket defaults to
`/var/run/picoclaw-p1f-control.sock`. The installed binary can query or change
the self-use desktop-pet state without cloud access:

```text
picoclaw-p1f -companion-control status
picoclaw-p1f -companion-control mute
picoclaw-p1f -companion-control unmute
picoclaw-p1f -companion-control pause
picoclaw-p1f -companion-control resume
```

`mute` closes greeting and voice windows while leaving local vision running.
`pause` also persists the paused state and sends `stop-all` to the hardware
service so active audio or motion is stopped. `resume` allows later work again;
there is no user-facing sleep mode.

It intentionally excludes the general PicoClaw gateway, other channels, media,
tools, skills, MCP, cron, SQLite, long-term memory, and self-update.

Configure the Feishu application for long-connection event delivery and leave
`encrypt_key` empty. Only `im.message.receive_v1` text events are accepted.

Build with `deploy/p1f/build-minimal.sh`. Secrets must be provided through
`file://` or `file-env://STATE_ENV/relative/path` references and must not be
committed. Direct `env://` secret values are rejected. Non-secret runtime
release/state paths may use environment references so the same read-only
release can serve different device-state directories.

The build publishes `build/picoclaw-p1f-linux-armv7`,
`build/picoclaw-p1f-build.json`, and `build/picoclaw-p1f-evidence/`. Work is
performed under a same-filesystem temporary directory. Only after all checks
pass does the script atomically exchange evidence, binary, and finally the
manifest; the manifest is the publication commit marker. A failed build does
not replace an earlier successful publication or leave a new manifest.

Evidence records HEAD, clean/dirty state, tracked diff, the exact allowed
untracked list/archive, dependency list, toolchain, binary size, and SHA256.
The script captures Git evidence before and after the build and rejects any
change in status, tracked patch, HEAD/branch, untracked list, or untracked file
bytes. A final publication guard repeats the comparison immediately before
the atomic exchange. A dirty-tree binary must be published with this evidence;
HEAD alone is not a valid source identity.

The Go executable is resolved to an absolute path, pinned by SHA256, and
rechecked throughout the build. Evidence and manifest record that hash, Go
version, and the controlled `linux/arm/v7` `go env` fields. The script builds
the ARMv7 binary twice inside the temporary directory and publishes only when
the two files are byte-identical.

Before either ARMv7 build, the Harness runs four host-side compatibility gates:

- tagged P1F tests with `-mod=readonly` and cache bypass;
- the same tagged package tests under the Go race detector;
- tagged `go vet` for both P1F packages;
- a generic `./cmd/picoclaw` build using the repository's static
  `goolm,stdjson` tags and `CGO_ENABLED=0`, proving the P1F entry does not break
  the complete PicoClaw command without depending on host `libolm` packages.

Each command records a deterministic PASS file in schema-2 evidence. The
manifest exposes the four results under `verification`; the generic host
binary remains temporary, while its size and SHA256 are recorded before it is
deleted with the build workspace.

Untracked evidence is fail-closed. Before tests or any output write, the build
sorts every non-ignored untracked Git path and permits only these explicit P1F
classes:

- top-level Go source/tests under `cmd/picoclaw-p1f/`;
- top-level Go source/tests under `internal/p1fws/`;
- `deploy/p1f/test-*.sh` test scripts;
- `deploy/p1f/README*.md` deployment documentation.

All other untracked paths reject the build. Symlinks and other non-regular
files are rejected even when their names match. Sensitive names and common
secret, private-key, certificate, and configuration formats are rejected
before the allowlist check, including `.env`, `*secret*`, `*credential*`,
`*token*`, private/public key and certificate formats, and JSON/YAML/TOML/INI/
CONF-style files. Do not add secrets to Git to bypass this boundary. A new
legitimate P1F untracked class requires a reviewed allowlist change first.
The build archives and validates the untracked allowlist before and after all
tests, dependency checks, and both ARMv7 builds. The archives use sorted NUL-
delimited paths and normalized tar metadata so a byte comparison detects files
added, removed, replaced, or modified during the build.

A content gate scans the tracked Git patch and every regular text file in the
allowed untracked archive. It rejects high-confidence credential forms,
including private-key BEGIN markers, long `github_pat_` and `ghp_` values,
long OpenAI `sk-` values, full `AKIA` access-key IDs, and long Slack `xox*`
tokens. The scanner reports only source, credential class, and line number;
it never prints the matched bytes. Short lookalikes and public-key markers do
not trigger the gate. The scan runs during dry-run preflight and against each
exact before/after/publish-guard evidence archive.

Run only the boundary preflight, without tests or writing build outputs:

```sh
P1F_BUILD_DRY_RUN=1 deploy/p1f/build-minimal.sh
```

Run the reproducible allow/reject policy tests with:

```sh
deploy/p1f/test-build-minimal-untracked.sh
```

Run the offline atomicity, reproducibility, and TOCTOU fault-injection tests
with:

```sh
deploy/p1f/test-build-minimal-atomic.sh
```
