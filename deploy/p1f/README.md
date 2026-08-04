# PicoClaw on SSC306 P1F

This profile runs PicoClaw as the agent layer of the screenless P1F robot.

## Target

- Linux ARMv7 EABI5
- Static binary
- External language and multimodal models
- Feishu WebSocket channel
- No vendor SDK linked into the Go process

Build through the workspace harness:

```sh
/home/wille/robot/p1f-robot-workspace/harness/build-picoclaw.sh
```

The build requires Go 1.25.12 and the `goolm` tag. Without `goolm`, the Matrix dependency selects `libolm` and a `CGO_ENABLED=0` ARMv7 build fails.

## Runtime layout

```text
/opt/p1f-robot/picoclaw/bin/picoclaw
/opt/p1f-robot/picoclaw/config/config.json
/opt/p1f-robot/picoclaw/workspace/
/opt/p1f-robot/secrets/
```

`config.p1f.example.json` contains no usable credentials. Create the real configuration on the board or in a private deployment overlay. Never commit Feishu credentials or model API keys.

The profile disables shell execution, MCP, cron, and web search. Hardware
requests use the versioned allowlisted semantic protocol on
`/var/run/p1f-hwsvc.sock`; PicoClaw never receives a general `p1fctl`, shell,
MI, I2C, GPIO, motor-register, audio-device or file-path surface.

The `device-status` semantic action is read-only and separately constrained to
four literal Unix-socket requests: `network.status`, `vision.status`,
`motor.status`, and `audio.status`. PicoClaw validates their identities and
cross-field state before presenting a summary; no model or user-provided
command, path, device parameter, or readiness override enters that exchange.

Hardware action intent and result are durable in the board-local outbox. An
uncertain result is never automatically retried, and shutdown requests a
bounded `stop-all` before the hardware service is terminated.
