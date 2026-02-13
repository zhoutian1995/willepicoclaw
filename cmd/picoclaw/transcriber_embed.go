//go:build embed

package main

import (
	"github.com/sipeed/picoclaw/pkg/channels"
	"github.com/sipeed/picoclaw/pkg/voice"
)

func attachExtraTranscribers(_ *voice.GroqTranscriber, _ *channels.Manager) {
	// embed mode: only telegram, no extra transcriber attachments
}
