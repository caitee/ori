package crontool

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"ori/internal/bus"
	"ori/internal/cron"
	"ori/internal/tool"
)

type CronTool struct {
	tool.Defaults
	cronService *cron.CronService
	account     func(string) string
}

func NewCronTool(cronService *cron.CronService, account func(string) string) *CronTool {
	return &CronTool{
		cronService: cronService, account: account,
	}
}

func (t *CronTool) Name() string  { return "cron" }
func (t *CronTool) Label() string { return "Cron" }
func (t *CronTool) Description() string {
	return "Schedule reminders, one-time alerts, or recurring tasks. Use when user wants to be reminded of something, set a timer, or automate periodic messages. Actions: add (schedule), list (show all), remove (cancel)."
}
func (t *CronTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []any{"add", "list", "remove"},
				"description": "Action: add (create scheduled job), list (show all), remove (cancel)",
			},
			"message": map[string]any{
				"type":        "string",
				"description": "Reminder text (for add)",
			},
			"every_seconds": map[string]any{
				"type":        "integer",
				"description": "Repeat every N seconds (for recurring tasks, e.g. 3600 for hourly)",
			},
			"cron_expr": map[string]any{
				"type":        "string",
				"description": "Cron expression like '0 9 * * *' for daily at 9am (for scheduled tasks)",
			},
			"tz": map[string]any{
				"type":        "string",
				"description": "IANA timezone (e.g. 'America/Vancouver', 'Asia/Shanghai')",
			},
			"at": map[string]any{
				"type":        "string",
				"description": "ISO datetime for one-time execution (e.g. '2026-02-12T10:30:00')",
			},
			"job_id": map[string]any{
				"type":        "string",
				"description": "Job ID to remove (for remove action)",
			},
		},
		"required": []any{"action"},
		"examples": []any{
			map[string]any{"action": "add", "message": "Standup meeting in 10 minutes", "at": "2026-04-20T09:50:00"},
			map[string]any{"action": "add", "message": "Check CI pipeline", "every_seconds": 300},
			map[string]any{"action": "add", "message": "Daily report", "cron_expr": "0 9 * * *", "tz": "America/Vancouver"},
			map[string]any{"action": "list"},
			map[string]any{"action": "remove", "job_id": "abc123"},
		},
	}
}

func (t *CronTool) Execute(ctx context.Context, _ string, params map[string]any, _ tool.UpdateFn) (*tool.Result, error) {
	action, _ := params["action"].(string)

	origin, ok := bus.OriginFrom(ctx)
	if !ok || origin.Channel == "" || origin.ChatID == "" {
		return nil, fmt.Errorf("cron requires an originating chat")
	}
	route := cron.CronPayload{Channel: origin.Channel, To: origin.ChatID, SessionKey: cmp.Or(origin.SessionKey, origin.Channel+":"+origin.ChatID)}
	if origin.Channel != "cli" {
		route.Account = t.account(origin.Channel)
		if route.Account == "" {
			return nil, fmt.Errorf("channel %q cannot deliver reminders", origin.Channel)
		}
	}
	switch action {
	case "add":
		return t.addJob(ctx, route, params)
	case "list":
		text, err := t.listJobs(route)
		if err != nil {
			return nil, err
		}
		return tool.PlainTextResult(text), nil
	case "remove":
		return t.removeJob(ctx, route, params)
	}
	return nil, fmt.Errorf("unknown action: %s", action)
}

func (t *CronTool) addJob(ctx context.Context, route cron.CronPayload, params map[string]any) (*tool.Result, error) {
	message, _ := params["message"].(string)
	if message == "" {
		return tool.PlainTextResult("Error: message is required for add"), nil
	}
	tz, _ := params["tz"].(string)
	cronExpr, _ := params["cron_expr"].(string)
	if tz != "" && cronExpr == "" {
		return tool.PlainTextResult("Error: tz can only be used with cron_expr"), nil
	}

	var schedule cron.CronSchedule
	deleteAfterRun := false

	if everySeconds, ok := params["every_seconds"].(int); ok && everySeconds > 0 {
		if everySeconds > math.MaxInt64/1000 {
			return nil, fmt.Errorf("interval is too large")
		}
		schedule = cron.CronSchedule{
			Kind:    "every",
			EveryMs: int64(everySeconds) * 1000,
		}
	} else if cronExpr != "" {
		schedule = cron.CronSchedule{
			Kind: "cron",
			Expr: cronExpr,
			TZ:   tz,
		}
	} else if at, ok := params["at"].(string); ok && at != "" {
		dt, err := time.Parse(time.RFC3339, at)
		if err != nil {
			return tool.PlainTextResult(fmt.Sprintf("Error: invalid ISO datetime format '%s'. Expected format: YYYY-MM-DDTHH:MM:SS", at)), nil
		}
		schedule = cron.CronSchedule{
			Kind: "at",
			AtMs: dt.UnixMilli(),
		}
		deleteAfterRun = true
	} else {
		return tool.PlainTextResult("Error: either every_seconds, cron_expr, or at is required"), nil
	}

	name := message
	if len(name) > 30 {
		name = name[:30]
	}

	route.Message = message
	job, err := t.cronService.AddJob(ctx, name, schedule, route, deleteAfterRun)
	if err != nil {
		return nil, err
	}
	return tool.PlainTextResult(fmt.Sprintf("Created job '%s' (id: %s)", job.Name, job.ID)), nil
}

func (t *CronTool) listJobs(route cron.CronPayload) (string, error) {
	jobs, err := t.cronService.ListJobs(true)
	if err != nil {
		return "", err
	}
	if len(jobs) == 0 {
		return "No scheduled jobs.", nil
	}

	var lines []string
	for _, j := range jobs {
		if (!j.Enabled && j.State.LastStatus != "failed") || !belongsTo(j.Payload, route) {
			continue
		}
		timing := formatTiming(&j.Schedule)
		parts := []string{fmt.Sprintf("- %s (id: %s, %s)", j.Name, j.ID, timing)}
		if j.State.LastRunAtMs != nil {
			lastDt := time.UnixMilli(*j.State.LastRunAtMs).UTC()
			info := fmt.Sprintf("  Last run: %s — %s", lastDt.Format(time.RFC3339), j.State.LastStatus)
			if j.State.RetryAtMs == 0 && j.State.LastError != "" {
				info += fmt.Sprintf(" (%s)", j.State.LastError)
			}
			parts = append(parts, info)
		}
		if j.State.RetryAtMs != 0 {
			parts = append(parts, fmt.Sprintf("  Retry: %s (%s)", time.UnixMilli(j.State.RetryAtMs).UTC().Format(time.RFC3339), j.State.LastError))
		} else if j.State.NextRunAtMs != nil {
			nextDt := time.UnixMilli(*j.State.NextRunAtMs).UTC()
			parts = append(parts, fmt.Sprintf("  Next run: %s", nextDt.Format(time.RFC3339)))
		}
		lines = append(lines, strings.Join(parts, "\n"))
	}
	if len(lines) == 0 {
		return "No scheduled jobs.", nil
	}
	return "Scheduled jobs:\n" + strings.Join(lines, "\n"), nil
}

func (t *CronTool) removeJob(ctx context.Context, route cron.CronPayload, params map[string]any) (*tool.Result, error) {
	jobID, _ := params["job_id"].(string)
	if jobID == "" {
		return tool.PlainTextResult("Error: job_id is required for remove"), nil
	}
	removed, err := t.cronService.RemoveJob(ctx, jobID, func(p cron.CronPayload) bool { return belongsTo(p, route) })
	if err != nil {
		return nil, err
	}
	if removed {
		return tool.PlainTextResult(fmt.Sprintf("Removed job %s", jobID)), nil
	}
	return tool.PlainTextResult(fmt.Sprintf("Job %s not found", jobID)), nil
}

func formatTiming(schedule *cron.CronSchedule) string {
	switch schedule.Kind {
	case "cron":
		if schedule.TZ != "" {
			return fmt.Sprintf("cron: %s (%s)", schedule.Expr, schedule.TZ)
		}
		return fmt.Sprintf("cron: %s", schedule.Expr)
	case "every":
		ms := schedule.EveryMs
		if ms%3600000 == 0 {
			return fmt.Sprintf("every %dh", ms/3600000)
		}
		if ms%60000 == 0 {
			return fmt.Sprintf("every %dm", ms/60000)
		}
		if ms%1000 == 0 {
			return fmt.Sprintf("every %ds", ms/1000)
		}
		return fmt.Sprintf("every %dms", ms)
	case "at":
		if schedule.AtMs > 0 {
			dt := time.UnixMilli(schedule.AtMs).UTC()
			return fmt.Sprintf("at %s", dt.Format(time.RFC3339))
		}
	}
	return schedule.Kind
}

func belongsTo(p, route cron.CronPayload) bool {
	return p.Channel == route.Channel && p.Account == route.Account && p.To == route.To && cmp.Or(p.SessionKey, p.Channel+":"+p.To) == route.SessionKey
}
