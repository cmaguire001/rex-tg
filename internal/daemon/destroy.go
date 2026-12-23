package daemon

import (
	"context"
	"fmt"
	"strings"

	"rex-tg/internal/sender"
	"rex-tg/internal/store"
	"rex-tg/internal/telegram"
)

// destroyCommand deletes Telegram history, not the Rex pane. Reserving the
// topic blocks queue delivery while the destructive request is in flight.
func (d *daemon) destroyCommand(th store.Thread, updateID int64, args string) {
	reply := func(text string) {
		d.replyTopic(th, fmt.Sprintf("%d:destroy", updateID), text)
	}
	if strings.TrimSpace(args) != "confirm" {
		reply("To permanently delete this Telegram topic and its messages, type /destroy confirm. The Rex pane stays open.")
		return
	}
	if th.ChatID != d.ownerChat || th.MessageThreadID <= 1 || th.CurrentConversationID <= 0 || th.Status == store.ThreadClosed {
		reply("⛔ /destroy only works in a linked Telegram topic, not General.")
		return
	}
	if d.busy[th.ID] || d.recreating[th.ID] || d.delivering[th.ID] != nil || d.topicTerminating(th.ID) {
		reply("⛔ A topic operation is already in progress. No deletion was sent.")
		return
	}
	d.busy[th.ID] = true
	d.spawn(func() {
		defer d.emit(evDestroyDone{threadID: th.ID})
		unlock := d.lockTopic(th.ID)
		defer unlock()
		b, ok := d.topicBinding(th.ID, th.CurrentConversationID)
		if !ok || b.thread.ChatID != th.ChatID || b.thread.MessageThreadID != th.MessageThreadID {
			reply("⛔ The topic link changed. No deletion was sent.")
			return
		}
		if confirmed, err := d.topicDeletionConfirmed(th.ID); err != nil {
			reply("⛔ Could not check deletion state. No deletion was sent.")
			return
		} else if confirmed {
			d.detachDeletedTopic(b)
			return
		}
		err := d.snd.Call(sender.PriorityEdit, func(ctx context.Context, tg *telegram.Client) error {
			// Inside the closure: the sender queue can hold or retry
			// this job long after a check outside it passed.
			if err := d.ownerCheck(ctx); err != nil {
				return err
			}
			return tg.DeleteForumTopic(ctx, th.ChatID, th.MessageThreadID)
		})
		if err == nil || d.checkTopic(b.thread) == topicCheckDeleted {
			d.detachDeletedTopic(b)
			return
		}
		d.log.Warn("delete Telegram topic not confirmed", "thread", th.ID, "err", err)
		reply("⛔ Telegram did not confirm deletion. Check the topic before trying again. The Rex pane was not changed.")
	})
}
