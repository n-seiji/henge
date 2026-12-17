package slackbot

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/n-seiji/henge/internal/state"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
)

func TestWatchRules(t *testing.T) {
	for _, every := range []string{"29m", "30m", "1h", "平日 09:00", "0h", "nonsense"} {
		path := writeChannelRules(t, "channels:\n  C1:\n    watch: {task: analyze, every: "+every+"}\n")
		valid := every == "30m" || every == "1h" || every == "平日 09:00"
		if err := ValidateChannelRules(path); (err == nil) != valid {
			t.Errorf("%s: %v", every, err)
		}
	}
}

func TestChannelWatch(t *testing.T) {
	ctx := context.Background()
	api := &fakeSlack{topTimestamp: "100.1", channelMembers: []string{"U1"}}
	runner := followUpRunner("first translation", "second translation")
	b := newFollowUpBot(t, &fakeStore{}, api, runner)
	b.teamURL = "https://slack.test/"
	b.config.ChannelRulesFile = writeChannelRules(t, "channels:\n  C1:\n    watch: {every: 1h, task: Translate new posts into English, report_to: C2, search_in: [C3]}\n")
	b.allowedChannels["C2"] = struct{}{}
	dir := t.TempDir()
	reopen := func() {
		disk, err := state.NewStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		b.store = disk
	}
	reopen()
	now := followUpNow
	b.now = func() time.Time { return now }
	poll := func() {
		t.Helper()
		due, err := b.dueSchedules()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range due {
			b.fireSchedule(ctx, s)
		}
		now = now.Add(time.Hour)
	}
	poll()
	b.publishHome(ctx, "U1")
	if home := homeText(t, api, "U1"); !strings.Contains(home, "<#C1> — "+formatFollowUpTime(now)) {
		t.Fatal(home)
	}
	poll()
	if api.oldest == "" || runner.calls != 0 || len(api.posts) != 0 || api.channelInfoCalls != 0 {
		t.Fatalf("empty check: %d runs, %d posts, %d channel lookups", runner.calls, len(api.posts), api.channelInfoCalls)
	}
	api.history = []slack.Message{{Msg: slack.Msg{User: "UBOT", Timestamp: "122.1"}}}
	poll()
	if runner.calls != 0 || len(api.posts) != 0 || api.channelInfoCalls != 0 {
		t.Fatalf("own post: %d runs, %d posts, %d channel lookups", runner.calls, len(api.posts), api.channelInfoCalls)
	}
	api.history = []slack.Message{{Msg: slack.Msg{User: "UBOT", Text: "ignore", Timestamp: "123.2"}}, {Msg: slack.Msg{BotID: "BOTHER", Text: "alert", Timestamp: "123.1"}}}
	poll()
	if len(api.posts) != 2 || api.posts[0].channel != "C2" || api.posts[0].text != "🔁 監視: 新着1件" || api.posts[1].threadTS != "100.1" {
		t.Fatalf("posts: %+v", api.posts)
	}
	for _, want := range []string{"Translate new posts into English", "C1", "C3", "alert", "https://slack.test/archives/C1/p1231"} {
		if !strings.Contains(runner.prompts[0], want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, extra := range []string{"Search Slack", "Compare with", "Report key findings", "findings one per line", "with source links"} {
		if strings.Contains(runner.prompts[0], extra) {
			t.Errorf("unexpected instruction %q in translation task", extra)
		}
	}
	reopen()
	api.topTimestamp = "200.1"
	api.history = []slack.Message{{Msg: slack.Msg{Text: "another", Timestamp: "124.1"}}}
	poll()
	if api.oldest != "123.2" || runner.calls != 2 || strings.Contains(runner.prompts[1], "first translation") {
		t.Fatal("expected an independent run after restart")
	}
	b.HandleMessage(ctx, &slackevents.MessageEvent{Channel: "C2", ChannelType: "channel", User: "U1", ThreadTimeStamp: "100.1", TimeStamp: "300.1", Text: "停止"})
	reopen()
	poll()
	if runner.calls != 2 {
		t.Fatal("stop did not survive reconciliation")
	}
}

func (s *fakeSlack) History(_ context.Context, p *slack.GetConversationHistoryParameters) (*slack.GetConversationHistoryResponse, error) {
	s.oldest = p.Oldest
	return &slack.GetConversationHistoryResponse{Messages: s.history}, nil
}

func TestWatchHistoryPaginatesAndBoundsInput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conversations.history" || r.FormValue("oldest") != "100.1" || r.FormValue("channel") != "C1" {
			t.Error("wrong history window")
		}
		if r.FormValue("cursor") == "" {
			fmt.Fprint(w, `{"ok":true,"messages":[`)
			for i := 0; i < 50; i++ {
				if i > 0 {
					fmt.Fprint(w, ",")
				}
				fmt.Fprintf(w, `{"ts":"%d.1","text":"item"}`, 200-i)
			}
			fmt.Fprint(w, `],"has_more":true,"response_metadata":{"next_cursor":"more"}}`)
			return
		}
		fmt.Fprint(w, `{"ok":true,"messages":[{"ts":"150.1","bot_id":"BSELF"},{"ts":"149.1","text":"omitted"}]}`)
	}))
	defer server.Close()
	b := Bot{api: &webAPI{client: slack.New("test", slack.OptionAPIURL(server.URL+"/"))}, botID: "BSELF"}
	s := state.Schedule{Channel: "C1", Watch: &state.ChannelWatch{Since: "100.1"}}
	batch, err := b.watchHistory(context.Background(), s)
	if err != nil || len(batch.messages) != 50 || batch.count != 51 || batch.latest != "200.1" || batch.oldest != "149.1" {
		t.Fatalf("count=%d latest=%q oldest=%q err=%v", batch.count, batch.latest, batch.oldest, err)
	}
	title, prompt := b.watchReport(s, batch, []string{"C1"})
	if !strings.Contains(title, "新着51件") || !strings.Contains(title, "ほか1件") || !strings.Contains(title, "/p1491") || strings.Contains(prompt, "omitted") {
		t.Fatal(title)
	}
}

func TestWatchGuard(t *testing.T) {
	for _, tc := range []struct {
		private, public, report string
		allowed                 bool
	}{
		{"C1", "", "C2", false},
		{"C1", "C1", "C2", false},
		{"C2", "", "C2", false},
		{"C2", "C2", "C2", true},
		{"C3", "", "C2", false},
		{"C1", "", "C1", false},
		{"C1", "C1", "C1", true},
	} {
		api := &fakeSlack{
			channelInfos: map[string]ChannelInfo{tc.private: {Private: true}},
			topTimestamp: "100.1",
			history:      []slack.Message{{Msg: slack.Msg{Text: "alert", Timestamp: "99.1"}}},
		}
		runner := followUpRunner("checked")
		b := newFollowUpBot(t, &fakeStore{claim: true}, api, runner)
		b.allowedChannels["C2"] = struct{}{}
		rules := "channels:\n  C1:\n    watch: {every: 1h, task: analyze, report_to: " + tc.report + ", search_in: [C3]}\n"
		if tc.public == "C2" {
			rules += "  C2:\n"
		}
		if tc.public != "" {
			rules += "    slack_read: public\n"
		}
		b.config.ChannelRulesFile = writeChannelRules(t, rules)
		if _, err := b.dueSchedules(); err != nil {
			t.Fatal(err)
		}
		b.fireSchedule(context.Background(), b.store.Schedules()[0])
		if tc.allowed {
			if runner.calls != 1 || len(api.posts) != 2 || api.posts[0].channel != tc.report || api.posts[1].channel != tc.report {
				t.Errorf("%+v: %d runs, posts: %+v", tc, runner.calls, api.posts)
			}
		} else if runner.calls != 0 || len(api.posts) != 0 {
			t.Errorf("%+v: %d runs, posts: %+v", tc, runner.calls, api.posts)
		}
	}
}

func TestWatchInPrivateApprovalChannelUsesOwnScope(t *testing.T) {
	api := &fakeSlack{channelInfos: map[string]ChannelInfo{"C1": {Private: true}}, topTimestamp: "100.1", history: []slack.Message{{Msg: slack.Msg{Text: "alert", Timestamp: "99.1"}}}}
	runner := followUpRunner("checked")
	b := newFollowUpBot(t, &fakeStore{claim: true}, api, runner)
	b.config.ApprovalChannelID = "C1"
	b.config.ChannelRulesFile = writeChannelRules(t, "channels:\n  C1:\n    watch: {every: 30m, task: analyze}\n")
	if _, err := b.dueSchedules(); err != nil {
		t.Fatal(err)
	}
	b.fireSchedule(context.Background(), b.store.Schedules()[0])
	if runner.calls != 1 || !runner.access[0].Slack.OwnOnly || strings.Contains(runner.prompts[0], b.config.ChannelRulesFile) {
		t.Fatal("monitor inherited approval privileges")
	}
}
