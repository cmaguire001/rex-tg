package daemon

import (
	"path/filepath"
	"strings"
	"time"

	"rex-tg/internal/agents"
	"rex-tg/internal/automation"
	"rex-tg/internal/miniapp"
)

const (
	maxAutomationDefinitions = 200
	maxNonDeletedAutomations = 50
	maxAutomationLifetime    = 90 * 24 * time.Hour
	maxOneTimeHorizon        = 365 * 24 * time.Hour
)

func (c *controlPanel) automationAction(a miniapp.ControlAction) miniapp.ControlResult {
	d := c.d
	switch a.Op {
	case miniapp.OpAutomationSave:
		def := *a.Automation
		def.Owner = d.ownerUser
		if !agents.Runtime(def.Runtime).Valid() {
			return controlFail("Choose a supported origin agent.")
		}
		if err := def.Validate(); err != nil {
			return controlFail(err.Error())
		}
		now := d.now()
		if def.Trigger.Kind == automation.Once {
			if !def.Trigger.At.After(now) || def.Trigger.At.After(now.Add(maxOneTimeHorizon)) {
				return controlFail("Choose a one-time date within the next year.")
			}
		} else if !def.Expires.After(now) || def.Expires.After(now.Add(maxAutomationLifetime)) {
			return controlFail("Recurring automations need an expiry within 90 days.")
		}
		if def.Revision == 0 {
			// The result posts to def.Thread, so it must be a topic
			// of the paired owner's chat, not a previous owner's.
			if th, conv, ok, err := d.st.CurrentTopicConversation(d.ctx, def.Thread, def.Origin); err != nil || !ok || th.ChatID != d.ownerChat || string(conv.Runtime) != def.Runtime {
				return controlFail("Choose an open topic that still belongs to this exact agent session.")
			}
			definitions, err := d.st.AutomationDefinitions(d.ctx, d.ownerUser)
			if err != nil {
				return controlFail("Could not check the automation limit.")
			}
			nonDeleted := 0
			for _, existing := range definitions {
				if existing.State != automation.Deleted {
					nonDeleted++
				}
			}
			if len(definitions) >= maxAutomationDefinitions {
				return controlFail("The 200-definition history limit is full. Delete an item; finished and deleted records expire after 30 days.")
			}
			if nonDeleted >= maxNonDeletedAutomations {
				return controlFail("You have 50 non-deleted automations. Delete one before creating another.")
			}
		} else {
			old, err := d.st.Automation(d.ctx, d.ownerUser, def.ID)
			if err != nil || old.Revision != def.Revision || old.Thread != def.Thread || old.Origin != def.Origin || old.Runtime != def.Runtime {
				return controlFail("This automation changed or its origin cannot be verified. Refresh the panel.")
			}
			conv, err := d.st.Conversation(d.ctx, def.Origin)
			if err != nil || conv.ThreadID != def.Thread || string(conv.Runtime) != def.Runtime {
				return controlFail("This automation's original session cannot be verified.")
			}
		}
		saved, err := d.st.SaveAutomationDraft(d.ctx, def)
		if err != nil || !saved {
			return controlFail("Could not save this draft. Refresh the panel and try again.")
		}
		return miniapp.ControlResult{OK: true, Message: "Saved for review. Nothing will run until you approve it."}

	case miniapp.OpAutomationEnable:
		def, err := d.st.Automation(d.ctx, d.ownerUser, a.AutomationID)
		if err != nil || def.Revision != a.Revision {
			return controlFail("This automation changed. Refresh the panel before approving it.")
		}
		if err := def.Validate(); err != nil {
			return controlFail("This automation is not valid: " + err.Error())
		}
		var eventBaseline *automation.Observation
		if def.Action == automation.Pi {
			if d.piExecutable() == "" {
				return controlFail("The configured Pi command is unavailable. Nothing was started.")
			}
			if def.Trigger.Kind == automation.Event {
				path := expandAutomationPath(def.WatchPath, d.home)
				sample, err := automation.ReadFileObservation(path, d.home)
				if err != nil {
					return controlFail("The ready-record file is not available inside your home folder.")
				}
				eventBaseline = &sample
			}
		}
		now := d.now()
		var ok bool
		var enableErr error
		if eventBaseline != nil {
			ok, enableErr = d.st.EnableEventAutomation(d.ctx, d.ownerUser, def.ID, def.Revision, now, *eventBaseline)
		} else {
			ok, enableErr = d.st.EnableAutomation(d.ctx, d.ownerUser, def.ID, def.Revision, now)
		}
		if enableErr != nil || !ok {
			return controlFail("Could not enable this revision. Check its expiry and next run, then refresh.")
		}
		return miniapp.ControlResult{OK: true, Message: "Approved and enabled. Rex TG will use the exact origin; Pi has no tools in this preset."}

	case miniapp.OpAutomationPause:
		ok, err := d.st.StopAutomation(d.ctx, d.ownerUser, a.AutomationID, a.Revision, false)
		if err != nil || !ok {
			return controlFail("This automation changed or is not active. Refresh the panel.")
		}
		return miniapp.ControlResult{OK: true, Message: "Paused. A run that already started may finish."}

	case miniapp.OpAutomationDelete:
		ok, err := d.st.StopAutomation(d.ctx, d.ownerUser, a.AutomationID, a.Revision, true)
		if err != nil || !ok {
			return controlFail("This automation changed or was already deleted. Refresh the panel.")
		}
		return miniapp.ControlResult{OK: true, Message: "Deleted. A run that already started may finish."}

	case miniapp.OpAutomationResolve:
		ok, err := d.st.ResolveUnknownAutomationRun(d.ctx, d.ownerUser, a.AutomationID, a.Revision, a.RunID)
		if err != nil || !ok {
			return controlFail("This unknown run changed. Refresh the panel before resolving it.")
		}
		return miniapp.ControlResult{OK: true, Message: "Acknowledged. The uncertain occurrence was not retried; later occurrences may run."}
	}
	return controlFail("Unknown automation action.")
}

func expandAutomationPath(path, home string) string {
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}
