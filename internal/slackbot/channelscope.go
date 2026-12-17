package slackbot

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/n-seiji/henge/internal/codex"
	"github.com/n-seiji/henge/internal/slackguard"
	"github.com/n-seiji/henge/internal/workspace"
)

const (
	channelScopeTTL = 30 * 24 * time.Hour
	openChannelsTTL = time.Hour
	ownChannelNote  = "[Note from henge: %sSlack search and read tools only return content from this channel. Limit Slack searches to this channel, for example with in:#channel-name. If you need information from elsewhere in Slack, ask the requester to paste it instead of guessing]"
)

type ChannelInfo struct {
	Name     string
	Private  bool
	External bool
}

type channelScope struct {
	area         workspace.Area
	channel      string
	name         string
	slackLimited bool
	kind         string
	rule         channelRule
	hidden       []string
}

type cachedScope struct {
	scope   channelScope
	expires time.Time
}

func (b *Bot) channelScope(ctx context.Context, channel string) channelScope {
	// A DM reads public channels like an open channel: only its own user reads
	// the answers.
	if isDirectMessage(channel) {
		return channelScope{area: workspace.Closed(channel), channel: channel}
	}
	if b.sharedWritable(channel) {
		return channelScope{channel: channel}
	}
	return b.lookupChannelScope(ctx, channel)
}

func (b *Bot) lookupChannelScope(ctx context.Context, channel string) channelScope {
	now := b.now()
	b.scopeMu.Lock()
	cached, ok := b.scopes[channel]
	b.scopeMu.Unlock()
	if ok && now.Before(cached.expires) {
		return cached.scope
	}
	// Not cached on failure, so the channel opens again once Slack answers.
	info, err := b.api.ChannelInfo(ctx, channel)
	if err != nil {
		log.Printf("slackbot: look up channel %q: %v; treating it as closed", channel, err)
		// Closed rather than open: a wrong open guess would expose the channel.
		return channelScope{area: workspace.Closed(channel), channel: channel, slackLimited: true, kind: "a channel whose type could not be checked"}
	}
	return b.cacheChannelScope(channel, info)
}

func (b *Bot) cacheChannelScope(channel string, info ChannelInfo) channelScope {
	scope := channelScope{channel: channel, name: info.Name}
	switch {
	case info.External:
		scope.area, scope.slackLimited, scope.kind = workspace.Closed(channel), true, "a channel shared with an external organization"
	case info.Private:
		scope.area, scope.slackLimited, scope.kind = workspace.Closed(channel), true, "a private channel"
	}
	b.scopeMu.Lock()
	if b.scopes == nil {
		b.scopes = make(map[string]cachedScope)
	}
	b.scopes[channel] = cachedScope{scope: scope, expires: b.now().Add(channelScopeTTL)}
	b.scopeMu.Unlock()
	return scope
}

func (scope channelScope) ownOnly() bool {
	switch scope.rule.SlackRead {
	case slackReadOwn:
		return true
	case slackReadPublic:
		return false
	}
	return scope.slackLimited
}

func (scope channelScope) note() string {
	if !scope.ownOnly() {
		return ""
	}
	kind := ""
	if scope.kind != "" {
		kind = "this channel is " + scope.kind + ". "
	}
	return "\n\n" + fmt.Sprintf(ownChannelNote, kind)
}

func (scope channelScope) slack() codex.SlackScope {
	return codex.SlackScope{Channel: scope.channel, Name: scope.name, OwnOnly: scope.ownOnly()}
}

// A failed refresh keeps the previous list: a stale list only lacks channels
// created since, which the guard then refuses.
func (b *Bot) refreshOpenChannels(ctx context.Context) {
	if b.config.SlackOpenChannelsFile == "" {
		return
	}
	b.openChannelsMu.Lock()
	defer b.openChannelsMu.Unlock()
	now := b.now()
	if now.Before(b.openChannelsNext) {
		return
	}
	b.openChannelsNext = now.Add(time.Minute)
	channels, err := b.api.OpenChannels(ctx)
	if err != nil {
		log.Printf("slackbot: list public channels for the Slack guard: %v", err)
		return
	}
	if err := slackguard.WriteOpenChannels(b.config.SlackOpenChannelsFile, channels); err != nil {
		log.Printf("slackbot: save public channels for the Slack guard: %v", err)
		return
	}
	b.openChannelsNext = now.Add(openChannelsTTL)
}
