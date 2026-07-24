# P1F minimal Feishu runtime

This target supports text-only Feishu direct messages, group mentions, one
OpenAI-compatible chat-completions endpoint, and eight in-memory context rounds.

It intentionally excludes the general PicoClaw gateway, other channels, media,
tools, skills, MCP, cron, SQLite, long-term memory, and self-update.

Configure the Feishu application for long-connection event delivery and leave
`encrypt_key` empty. Only `im.message.receive_v1` text events are accepted.

Build with `deploy/p1f/build-minimal.sh`. Secrets must be provided through
`file://` or `env://` references and must not be committed.
