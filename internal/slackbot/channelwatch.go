package slackbot

import (
	"context"
	"errors"
	"fmt"
	"log"

	"slices"
	"strings"
	"time"

	"github.com/n-seiji/henge/internal/codex"
	"github.com/n-seiji/henge/internal/memory"
	"github.com/n-seiji/henge/internal/state"
)

const minWatchInterval = 30 * time.Minute

func watchChannelID(id string) bool { return memory.ValidChannelID(id) && !isDirectMessage(id) }

type watchRule struct {
	Every    string   `yaml:"every"`
	Task     string   `yaml:"task"`
	SearchIn []string `yaml:"search_in"`
	ReportTo string   `yaml:"report_to"`
}

func (w watchRule) validate(channel string) error {
	for _, id := range append([]string{channel, w.destination(channel)}, w.SearchIn...) {
		if !watchChannelID(id) {
			return fmt.Errorf("invalid channel ID %q", id)
		}
	}
	if strings.TrimSpace(w.Task) == "" {
		return errors.New("task is required")
	}
	if d, err := time.ParseDuration(w.Every); err == nil && d >= minWatchInterval {
		return nil
	}
	if _, err := codex.ParseScheduleSpec(w.Every); err != nil {
		return fmt.Errorf("every must be a schedule or an interval of at least %s", minWatchInterval)
	}
	return nil
}

func (w watchRule) destination(channel string) string {
	if w.ReportTo != "" {
		return w.ReportTo
	}
	return channel
}

func watchKey(channel string) string { return "watch:" + channel }

func (w watchRule) matches(s state.Schedule) bool {
	return s.Watch != nil && s.Spec == w.Every && s.Task == w.Task && s.Watch.ReportTo == w.destination(s.Channel) && slices.Equal(s.Watch.SearchIn, w.SearchIn)
}

func (b *Bot) dueSchedules() ([]state.Schedule, error) {
	b.watchMu.Lock()
	defer b.watchMu.Unlock()
	rules, err := readChannelRules(b.config.ChannelRulesFile)
	if err != nil {
		log.Printf("slackbot: skip channel watches: %v", err)
	} else if err = b.syncWatches(rules); err != nil {
		return nil, err
	}
	return b.store.TakeDueSchedules(b.now(), b.nextOccurrence)
}

func (b *Bot) syncWatches(rules channelRulesFile) error {
	current := map[string]state.Schedule{}
	for _, s := range b.store.Schedules() {
		if s.Watch == nil {
			continue
		}
		current[s.Channel] = s
		if rules.Channels[s.Channel].Watch == nil {
			if _, _, err := b.store.DeleteSchedule(watchKey(s.Channel)); err != nil {
				return err
			}
		}
	}
	for channel, rule := range rules.Channels {
		w := rule.Watch
		old := current[channel]
		if w == nil || w.matches(old) {
			continue
		}
		now := b.now()
		since := fmt.Sprintf("%d.%06d", now.Unix(), now.Nanosecond()/1000)
		if old.Watch != nil && !old.Watch.Stopped {
			since = old.Watch.Since
		}
		s := state.Schedule{Channel: channel, Spec: w.Every, Task: w.Task, CreatedAt: now, Watch: &state.ChannelWatch{Since: since, ReportTo: w.destination(channel), SearchIn: w.SearchIn}}
		s.NextAt = b.nextOccurrence(s)
		if err := b.store.SetSchedule(watchKey(channel), s); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) watchSchedule(channel string) (state.Schedule, bool) {
	for _, s := range b.store.Schedules() {
		if s.Watch != nil && s.Channel == channel && !s.Watch.Stopped {
			return s, true
		}
	}
	return state.Schedule{}, false
}

func (b *Bot) isWatchReport(key string) bool {
	_, ok := b.store.GetThread(watchKey(key))
	return ok
}

func (b *Bot) reportSchedule(key string) (state.Schedule, bool) {
	id, ok := b.store.GetThread(watchKey(key))
	if !ok {
		return state.Schedule{}, false
	}
	channel, _, _ := strings.Cut(id, ":")
	s, ok := b.watchSchedule(channel)
	return s, ok && watchID(s) == id
}

func (b *Bot) stopChannelWatch(key string) bool {
	b.watchMu.Lock()
	defer b.watchMu.Unlock()
	s, ok := b.reportSchedule(key)
	if !ok {
		return false
	}
	w := *s.Watch
	w.Stopped = true
	s.Watch = &w
	if err := b.store.SetSchedule(watchKey(s.Channel), s); err != nil {
		log.Printf("slackbot: stop watch: %v", err)
		return false
	}
	return true
}

func watchID(s state.Schedule) string { return fmt.Sprintf("%s:%d", s.Channel, s.CreatedAt.UnixNano()) }

func (b *Bot) watchAccess(ctx context.Context, s state.Schedule) ([]string, error) {
	rules, err := readChannelRules(b.config.ChannelRulesFile)
	if err != nil {
		return nil, err
	}
	w := rules.Channels[s.Channel].Watch
	if w == nil || !w.matches(s) {
		return nil, errors.New("watch changed")
	}
	dest := s.Watch.ReportTo
	cross := dest != s.Channel || slices.ContainsFunc(w.SearchIn, func(other string) bool { return other != s.Channel })
	var names []string
	seen := map[string]bool{}
	for _, id := range append([]string{s.Channel, dest}, w.SearchIn...) {
		if seen[id] {
			continue
		}
		seen[id] = true
		if (id == s.Channel || id == dest) && !b.channelAllowed(id) {
			return nil, fmt.Errorf("channel %s is not allowed", id)
		}
		info, err := b.api.ChannelInfo(ctx, id)
		if err != nil {
			return nil, err
		}
		scope := b.cacheChannelScope(id, info)
		scope.rule = rules.Channels[id]
		if scope.slackLimited && id != dest {
			return nil, fmt.Errorf("cannot read closed channel %s from %s", id, dest)
		}
		if (id == dest || id == s.Channel) && scope.ownOnly() && cross {
			return nil, fmt.Errorf("channel %s only allows its own history", id)
		}
		if id == s.Channel || slices.Contains(w.SearchIn, id) {
			name := id
			if info.Name != "" {
				name += " (in:" + info.Name + ")"
			}
			names = append(names, name)
		}
	}
	return names, nil
}
