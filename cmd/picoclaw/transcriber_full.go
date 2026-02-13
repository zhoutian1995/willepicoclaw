//go:build !embed

package main

import (
	"github.com/sipeed/picoclaw/pkg/channels"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/voice"
)

func attachExtraTranscribers(transcriber *voice.GroqTranscriber, channelManager *channels.Manager) {
	if discordChannel, ok := channelManager.GetChannel("discord"); ok {
		if dc, ok := discordChannel.(*channels.DiscordChannel); ok {
			dc.SetTranscriber(transcriber)
			logger.InfoC("voice", "Groq transcription attached to Discord channel")
		}
	}
	if slackChannel, ok := channelManager.GetChannel("slack"); ok {
		if sc, ok := slackChannel.(*channels.SlackChannel); ok {
			sc.SetTranscriber(transcriber)
			logger.InfoC("voice", "Groq transcription attached to Slack channel")
		}
	}
}
