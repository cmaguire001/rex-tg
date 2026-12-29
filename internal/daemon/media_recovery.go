package daemon

import (
	"rex-tg/internal/store"
)

const (
	voicePendingBody     = `{"v":1,"processing":"voice"}`
	voiceInterruptedText = "❌ Voice note processing was interrupted before it was queued. Send the voice note again."
)

// mediaWorkNotice stores the terminal notice and clears the work marker in
// one transaction, only while th is still the paired owner's topic: a
// voice note or download that fails after unpair, before the old daemon
// exits, queues no reply behind the unpair cleanup. A refused insert (or
// a failed write) leaves the marker for startup recovery to clear.
func (d *daemon) mediaWorkNotice(th store.Thread, updateID int64, key, text string) bool {
	queued, _ := d.mediaWorkNoticeIfOwner(th, updateID, key, text)
	return queued
}

// mediaWorkNoticeIfOwner is the conditional insert behind mediaWorkNotice
// and startup recovery: the notice queues and the marker clears only
// while th is still the paired owner's topic, checked in the insert's transaction, so an unpair
// landing between the caller's owner check and the insert queues nothing
// behind the unpair cleanup. queued is false with a nil error when the
// owner changed in that window; the marker is then still there for the
// caller to clear.
func (d *daemon) mediaWorkNoticeIfOwner(th store.Thread, updateID int64, key, text string) (queued bool, err error) {
	it := store.OutboxItem{
		ThreadID: th.ID, Key: key, Kind: "notice", Silent: true,
		Parts: []store.PartContent{{Content: text, Format: store.FormatHTML}},
	}
	_, _, owner, err := d.st.EnqueueWithInboundBodyIfOwnerChat(d.ctx, updateID, "", it, th.ChatID)
	if err != nil {
		d.log.Warn("queue media notice", "update", updateID, "err", err)
		return false, err
	}
	if owner {
		d.snd.Wake()
	}
	return owner, nil
}
