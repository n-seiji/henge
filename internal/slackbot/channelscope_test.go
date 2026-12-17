package slackbot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/n-seiji/henge/internal/codex"
	"github.com/n-seiji/henge/internal/slackguard"
	"github.com/n-seiji/henge/internal/state"
	"github.com/n-seiji/henge/internal/workspace"
)

func completedRunner() *fakeRunner {
	return &fakeRunner{responses: []runnerResponse{
		{result: &codex.TurnResult{Completed: true, Messages: []string{"Work completed."}}},
	}}
}

func TestClosedChannelTurnsAreKeptApart(t *testing.T) {
	tests := []struct {
		name string
		info ChannelInfo
		err  error
		kind string
	}{
		{name: "private", info: ChannelInfo{Private: true}, kind: "a private channel"},
		{name: "slack connect", info: ChannelInfo{External: true}, kind: "a channel shared with an external organization"},
		{name: "lookup failure", err: errors.New("missing_scope"), kind: "a channel whose type could not be checked"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			api := &fakeSlack{channelInfos: map[string]ChannelInfo{"C1": test.info}, channelInfoErr: test.err}
			runner := completedRunner()
			bot := newTestBot(t, &fakeStore{claim: true}, api, runner)
			workspaces := &fakeWorkspaces{}
			bot.config.Workspaces = workspaces

			bot.HandleMention(context.Background(), mention())

			if !reflect.DeepEqual(workspaces.areas, []workspace.Area{workspace.Closed("C1")}) {
				t.Fatalf("areas = %v, want the channel's own closed area", workspaces.areas)
			}
			if !reflect.DeepEqual(runner.denied, [][]string{{"/home/workspace", "/home/checkouts", "/shared/plain"}}) {
				t.Fatalf("denied = %v, want the open threads' files hidden", runner.denied)
			}
			if !reflect.DeepEqual(runner.access, []codex.Access{{Slack: codex.SlackScope{Channel: "C1", OwnOnly: true}}}) {
				t.Fatalf("access = %+v, want Slack limited to the channel itself", runner.access)
			}
			if len(runner.prompts) != 1 || !strings.Contains(runner.prompts[0], test.kind) || !strings.Contains(runner.prompts[0], "only return content from this channel") {
				t.Fatalf("prompt = %q, want the closed channel note naming %q", runner.prompts, test.kind)
			}
		})
	}
}

func TestDirectMessagesKeepFilesApartButReadPublicChannels(t *testing.T) {
	api := &fakeSlack{}
	bot := newTestBot(t, &fakeStore{claim: true}, api, completedRunner())
	scope := bot.channelScope(context.Background(), "D1", false)
	if scope.area != workspace.Closed("D1") || scope.slack() != (codex.SlackScope{Channel: "D1"}) {
		t.Fatalf("DM scope = %+v, want its own area reading public channels", scope)
	}
	if api.channelInfoCalls != 0 {
		t.Fatalf("ChannelInfo calls = %d, want none for a DM", api.channelInfoCalls)
	}
}

func TestApprovalChannelStaysOpen(t *testing.T) {
	api := &fakeSlack{channelInfos: map[string]ChannelInfo{"CAPPROVAL": {Private: true}}}
	bot := newTestBot(t, &fakeStore{claim: true}, api, completedRunner())
	bot.config.ApprovalChannelID = "CAPPROVAL"
	if scope := bot.channelScope(context.Background(), "CAPPROVAL", bot.sharedWritable("CAPPROVAL")); !reflect.DeepEqual(scope, channelScope{channel: "CAPPROVAL"}) {
		t.Fatalf("approval channel scope = %+v, want open", scope)
	}
}

func TestOpenChannelTurnsReadPublicChannelsThroughTheGuard(t *testing.T) {
	api := &fakeSlack{
		channelInfos: map[string]ChannelInfo{"C1": {Name: "general"}},
		openChannels: []slackguard.Channel{{ID: "C1", Name: "general"}, {ID: "C2", Name: "random"}},
	}
	runner := completedRunner()
	bot := newTestBot(t, &fakeStore{claim: true}, api, runner)
	bot.config.SlackOpenChannelsFile = filepath.Join(t.TempDir(), "open-channels.json")

	bot.HandleMention(context.Background(), mention())

	if !reflect.DeepEqual(runner.access, []codex.Access{{Slack: codex.SlackScope{Channel: "C1", Name: "general"}}}) {
		t.Fatalf("access = %+v, want the channel's own scope with public channels", runner.access)
	}
	saved, err := os.ReadFile(bot.config.SlackOpenChannelsFile)
	if err != nil || !strings.Contains(string(saved), `"id":"C2"`) {
		t.Fatalf("open channel list = %s, %v, want the public channels", saved, err)
	}
}

func TestChannelScopeIsCachedForAWhile(t *testing.T) {
	api := &fakeSlack{channelInfos: map[string]ChannelInfo{"C1": {Private: true}}}
	bot := newTestBot(t, &fakeStore{claim: true}, api, completedRunner())
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	bot.now = func() time.Time { return now }

	bot.channelScope(context.Background(), "C1", false)
	bot.channelScope(context.Background(), "C1", false)
	if api.channelInfoCalls != 1 {
		t.Fatalf("ChannelInfo calls = %d, want 1 within the cache time", api.channelInfoCalls)
	}
	now = now.Add(channelScopeTTL + time.Second)
	bot.channelScope(context.Background(), "C1", false)
	if api.channelInfoCalls != 2 {
		t.Fatalf("ChannelInfo calls = %d, want a new lookup after the cache time", api.channelInfoCalls)
	}

	api.channelInfoErr = errors.New("ratelimited")
	now = now.Add(channelScopeTTL + time.Second)
	bot.channelScope(context.Background(), "C1", false)
	api.channelInfoErr = nil
	bot.channelScope(context.Background(), "C1", false)
	if api.channelInfoCalls != 4 {
		t.Fatalf("ChannelInfo calls = %d, want a failed lookup retried", api.channelInfoCalls)
	}
}

func TestSubscribedPrivateChannelRepliesAreHandled(t *testing.T) {
	store := &fakeStore{claim: true, subscriptions: map[string]state.Subscription{"C1:100.1": {ExpiresAt: time.Now().Add(time.Hour)}}}
	runner := completedRunner()
	api := &fakeSlack{channelInfos: map[string]ChannelInfo{"C1": {Private: true}}}
	bot := newTestBot(t, store, api, runner)
	event := messageReply("U1", "100.2", "続きをお願いします")
	event.ChannelType = "group"

	bot.HandleMessage(context.Background(), event)

	if runner.calls != 1 {
		t.Fatalf("runner calls = %d, want the private channel reply handled", runner.calls)
	}
}
