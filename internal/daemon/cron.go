package daemon

import (
	"errors"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/schedule"
)

func scheduledJobs(cfg *config.Config, after, until time.Time) ([]Job, error) {
	var jobs []Job
	for name, flow := range cfg.Flows {
		if flow.On.Schedule == "" {
			continue
		}
		zone := flow.On.TZ
		if zone == "" {
			zone = "UTC"
		}
		cron, err := schedule.Parse(flow.On.Schedule, zone)
		if err != nil {
			return nil, err
		}
		for next, err := cron.Next(after); err == nil && !next.After(until); next, err = cron.Next(next) {
			for project := range cfg.Projects {
				jobs = append(jobs, scheduledJob(project, name, next.Format(time.RFC3339)))
				if len(jobs) > 10_000 {
					return nil, errors.New("scheduled-job budget exhausted")
				}
			}
		}
	}
	return jobs, nil
}

func scheduledJob(project, name, scheduledAt string) Job {
	key := project + ":" + name + ":" + scheduledAt
	return Job{Key: key, Run: journal.RunKey(key), Project: project, Flow: name, Trust: "maintainer",
		Event: core.Event{ID: "cron:" + key, Source: "cron", Kind: "tick", Verified: true,
			Subject: "Scheduled flow " + name, Body: scheduledAt,
			Sender: core.Identity{Scheme: "mint", ID: "clock"}, Thread: core.ThreadRef{Source: "cron", Key: key}}}
}
