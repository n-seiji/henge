package slackbot

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/n-seiji/henge/internal/codex"
	"github.com/n-seiji/henge/internal/state"
)

const (
	maxRemindersPerUser  = 20
	maxReminderTextRunes = 500
	// A reminder is late when the bot was down at its time.
	reminderLateAfter = 5 * time.Minute
)

// Only a person's request may change reminders, like schedules.
func (b *Bot) applyReminder(trigger processingTrigger, output workOutput) (notice, set string) {
	if !output.reminderInvalid && output.reminder == nil {
		return "", ""
	}
	if trigger.source != mentionTrigger && trigger.source != messageTrigger {
		log.Printf("slackbot: ignore reminder from an unattended turn in %s:%s", trigger.channel, trigger.threadTS)
		return b.text().reminderSourceNotice, ""
	}
	if output.reminderInvalid {
		return b.text().reminderInvalidNotice, ""
	}
	request := output.reminder
	if request.Stop {
		removed := b.stopReminders(trigger.channel, trigger.threadTS)
		if removed == 0 {
			return "", ""
		}
		return fmt.Sprintf(b.text().reminderStopNotice, removed), ""
	}
	now := b.now()
	dueAt, err := codex.ReminderDueAt(request.When, now)
	if err != nil {
		log.Printf("slackbot: reject reminder time %q in %s:%s: %v", request.When, trigger.channel, trigger.threadTS, err)
		return fmt.Sprintf(b.text().reminderTimeNotice, shortDetail(request.When), codex.ReminderRange()), ""
	}
	pending := 0
	for _, reminder := range b.store.Reminders() {
		if reminder.AuthorID == trigger.authorID {
			pending++
		}
	}
	if pending >= maxRemindersPerUser {
		return fmt.Sprintf(b.text().reminderLimitNotice, maxRemindersPerUser), ""
	}
	reminder := state.Reminder{
		// One reminder per request, so the request's message keys it.
		ID:        threadRef(trigger.channel, trigger.threadTS) + ":" + trigger.timestamp,
		Channel:   trigger.channel,
		ThreadTS:  trigger.threadTS,
		AuthorID:  trigger.authorID,
		Text:      clipText(request.Text, maxReminderTextRunes),
		DueAt:     dueAt,
		CreatedAt: now,
	}
	if err := b.store.AddReminder(reminder); err != nil {
		log.Printf("slackbot: save reminder %q: %v", reminder.ID, err)
		return b.text().reminderInvalidNotice, ""
	}
	return "", fmt.Sprintf(b.text().reminderSetNotice, formatFollowUpTime(reminder.DueAt))
}

// Posting starts no work, so it does not wait for a turn slot.
func (b *Bot) runReminders(ctx context.Context) {
	for {
		due, err := b.store.TakeDueReminders(b.now())
		if err != nil {
			log.Printf("slackbot: take due reminders: %v", err)
		}
		for _, reminder := range due {
			b.fireReminder(ctx, reminder)
		}
		if err := b.sleep(ctx, followUpPollInterval); err != nil {
			return
		}
	}
}

// Access is checked again, since the user or channel may have lost it.
func (b *Bot) fireReminder(ctx context.Context, reminder state.Reminder) {
	if !b.userAllowed(reminder.AuthorID) || !b.conversationAllowed(reminder.Channel) {
		log.Printf("slackbot: drop reminder %q: user %q or channel is no longer allowed", reminder.ID, reminder.AuthorID)
		return
	}
	text := fmt.Sprintf(b.text().reminderMessage, reminder.AuthorID, reminder.Text)
	if b.now().Sub(reminder.DueAt) > reminderLateAfter {
		text += fmt.Sprintf(b.text().reminderLateSuffix, formatFollowUpTime(reminder.DueAt))
	}
	if err := b.post(ctx, reminder.Channel, reminder.ThreadTS, text); err != nil {
		log.Printf("slackbot: post reminder %q: %v", reminder.ID, err)
	}
}

func (b *Bot) stopReminders(channel, threadTS string) int {
	removed, err := b.store.DeleteReminders(func(reminder state.Reminder) bool {
		return reminder.Channel == channel && reminder.ThreadTS == threadTS
	})
	if err != nil {
		log.Printf("slackbot: stop reminders %s:%s: %v", channel, threadTS, err)
	}
	return len(removed)
}
