package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/schedule"
	"github.com/JanDeDobbeleer/mint/internal/strictjson"
)

type NextResult struct {
	Date     string `json:"date"`
	State    string `json:"state"`
	Head     string `json:"head,omitempty"`
	Excluded []int  `json:"excluded,omitempty"`
	PR       int    `json:"pr,omitempty"`
}

type nextState struct {
	Date       string `json:"date"`
	Active     string `json:"active"`
	Roster     []Pull `json:"roster"`
	Completed  []int  `json:"completed"`
	Excluded   []int  `json:"excluded"`
	Generation int    `json:"generation"`
	PR         int    `json:"pr"`
}

func (g *GitHub) roster(ctx context.Context, base string, integrationRefs map[string]bool) ([]Pull, error) {
	var roster []Pull
	target := g.prefix() + "/pulls?state=open&per_page=100&base=" + url.QueryEscape(base)
	visited := make(map[string]bool)
	for page := 0; target != ""; page++ {
		if page >= 100 || visited[target] {
			return nil, errors.New("integration discovery pagination exceeds its budget")
		}
		visited[target] = true
		response, err := g.api.Request(ctx, "GET", target, nil)
		if err != nil {
			return nil, err
		}
		var pulls []struct {
			Number int `json:"number"`
		}
		if response == nil || json.Unmarshal(response.Body, &pulls) != nil || pulls == nil {
			return nil, errors.New("integration discovery is malformed")
		}
		for _, pull := range pulls {
			candidate, err := g.Eligible(ctx, pull.Number, "")
			if errors.Is(err, ErrNotReady) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if integrationRefs[candidate.Ref] {
				continue
			}
			roster = append(roster, candidate)
			if len(roster) > 128 {
				return nil, errors.New("integration candidate budget exhausted")
			}
		}
		target = response.Next
	}
	slices.SortFunc(roster, func(a, b Pull) int { return a.Number - b.Number })
	return roster, nil
}

func (g *GitHub) integrationMerged(ctx context.Context, number int, head, base string) (bool, error) {
	var pull struct {
		State string `json:"state"`
		Merge string `json:"merge_commit_sha"`
		Head  struct {
			SHA  string `json:"sha"`
			Repo struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			Repo struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"base"`
		Number int  `json:"number"`
		Merged bool `json:"merged"`
	}
	if _, err := g.read(ctx, fmt.Sprintf("/pulls/%d", number), &pull); err != nil {
		return false, err
	}
	if pull.Number != number || pull.Head.Repo.ID != g.project.RepositoryID ||
		pull.Base.Repo.ID != g.project.RepositoryID || pull.Head.SHA != head || pull.Base.Ref != base {
		return false, errors.New("integration pull request identity changed")
	}
	if !pull.Merged {
		return false, nil
	}
	if pull.State != "closed" || !shaPattern.MatchString(pull.Merge) {
		return false, errors.New("integration merge confirmation is invalid")
	}
	return true, nil
}

func finishNext(ctx context.Context, log *journal.Journal, day, batch journal.Record, progress nextState) error {
	if batch.State.Stage != "done" {
		if _, err := saveNext(ctx, log, batch, progress, "done"); err != nil {
			return err
		}
	}
	_, err := saveNext(ctx, log, day, progress, "done")
	return err
}

func saveNext(ctx context.Context, log *journal.Journal, record journal.Record, state nextState, stage string) (journal.Record, error) {
	payload, err := json.Marshal(state)
	if err != nil {
		return journal.Record{}, errors.New("integration state cannot be encoded")
	}
	next := record.State
	next.Stage = stage
	next.LeaseUntil = time.Now().UTC().Add(journal.LeaseDuration)
	return log.Save(ctx, record, next, payload)
}

func ownNextRecord(ctx context.Context, log *journal.Journal, record journal.Record) (journal.Record, error) {
	if record.State.Owner == log.Owner() && record.State.LeaseUntil.After(time.Now()) {
		return log.Renew(ctx, record)
	}
	return log.Takeover(ctx, record)
}

func nextPayload(record journal.Record) (nextState, error) {
	if len(record.Checkpoint) == 0 {
		return nextState{}, nil
	}
	var state nextState
	if strictjson.Decode(record.Checkpoint, 1<<20, &state) != nil || state.Generation < 0 ||
		state.Generation > 16 || len(state.Roster) > 128 {
		return nextState{}, errors.New("integration journal payload is invalid")
	}
	return state, nil
}

func (g *GitHub) base(ctx context.Context) (string, string, error) {
	var metadata struct {
		Branch string `json:"default_branch"`
		ID     int64  `json:"id"`
	}
	if _, err := g.read(ctx, "", &metadata); err != nil {
		return "", "", err
	}
	if metadata.ID != g.project.RepositoryID || metadata.Branch == "" {
		return "", "", errors.New("integration repository identity does not match")
	}
	base := g.project.Integration.Where.Base
	if base == "" {
		base = metadata.Branch
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if _, err := g.read(ctx, "/git/ref/heads/"+url.PathEscape(base), &ref); err != nil {
		return "", "", err
	}
	if !shaPattern.MatchString(ref.Object.SHA) {
		return "", "", errors.New("integration baseline is invalid")
	}
	return base, ref.Object.SHA, nil
}

func (g *GitHub) Next(ctx context.Context, log *journal.Journal, configDigest string, now time.Time) (NextResult, error) {
	if g.project.Integration.Strategy != "next-branch" {
		return NextResult{}, errors.New("nightly integration requires the next-branch strategy")
	}
	cron, err := schedule.Parse(g.project.Integration.Schedule, g.project.Integration.TZ)
	if err != nil {
		return NextResult{}, err
	}
	date := cron.Date(now)
	records, err := log.List(ctx, configDigest)
	if err != nil {
		return NextResult{}, err
	}
	integrationRefs := make(map[string]bool)
	for _, record := range records {
		if record.State.Flow != "integration" {
			continue
		}
		integrationRefs["mint/"+record.State.Run] = true
		payload, err := nextPayload(record)
		if err != nil {
			return NextResult{}, err
		}
		if _, err := time.Parse(time.DateOnly, payload.Date); err != nil {
			continue
		}
		key := journal.RunKey("mint:next-day:v1:" + g.repo + ":" + payload.Date)
		if record.State.Run == key && record.State.Stage != "done" && payload.Date < date {
			date = payload.Date
		}
	}
	dayKey := journal.RunKey("mint:next-day:v1:" + g.repo + ":" + date)
	day, err := log.Load(ctx, dayKey, 0, configDigest)
	if errors.Is(err, journal.ErrNotFound) {
		if !cron.DueToday(now) {
			return NextResult{Date: date, State: "not_scheduled"}, nil
		}
		_, head, baseErr := g.base(ctx)
		if baseErr != nil {
			return NextResult{}, baseErr
		}
		day, err = log.Claim(ctx, dayKey, head, 0, "integration", configDigest)
		if err != nil {
			return NextResult{}, err
		}
	}
	if err != nil {
		return NextResult{}, err
	}
	if day.State.Stage == "done" {
		return NextResult{Date: date, State: "done"}, nil
	}
	day, err = ownNextRecord(ctx, log, day)
	if err != nil {
		if errors.Is(err, journal.ErrLease) {
			return NextResult{Date: date, State: "leased"}, nil
		}
		return NextResult{}, err
	}
	payload, err := nextPayload(day)
	if err != nil {
		return NextResult{}, err
	}
	if payload.Date == "" {
		payload.Date = date
		day, err = saveNext(ctx, log, day, payload, "integrating")
		if err != nil {
			return NextResult{}, err
		}
	}
	if payload.Date != date || day.State.Stage == "exhausted" {
		return NextResult{}, errors.New("integration day is invalid or exhausted its rebuild budget")
	}
	base, baseHead, err := g.base(ctx)
	if err != nil {
		return NextResult{}, err
	}
	if payload.Active == "" {
		roster, err := g.roster(ctx, base, integrationRefs)
		if err != nil {
			return NextResult{}, err
		}
		if len(roster) == 0 {
			if _, err := saveNext(ctx, log, day, payload, "done"); err != nil {
				return NextResult{}, err
			}
			return NextResult{Date: date, State: "no_candidates"}, nil
		}
		encoded, _ := json.Marshal(roster)
		batchKey := journal.RunKey("mint:next-batch:v1:" + dayKey + ":" + strconv.Itoa(payload.Generation) + ":" + string(encoded))
		batch, err := log.Load(ctx, batchKey, 0, configDigest)
		if errors.Is(err, journal.ErrNotFound) {
			batch, err = log.Claim(ctx, batchKey, baseHead, 0, "integration", configDigest)
		}
		if err != nil {
			return NextResult{}, err
		}
		batch, err = ownNextRecord(ctx, log, batch)
		if err != nil {
			return NextResult{}, err
		}
		payload.Active, payload.Roster = batch.State.Run, roster
		payload.Completed, payload.Excluded, payload.PR = nil, nil, 0
		if len(batch.Checkpoint) != 0 {
			prior, err := nextPayload(batch)
			if err != nil || prior.Date != date || prior.Generation != payload.Generation || prior.Active != batch.State.Run {
				return NextResult{}, errors.New("recovered integration batch does not match its day")
			}
			payload = prior
		} else {
			batch, err = saveNext(ctx, log, batch, payload, "integrating")
			if err != nil {
				return NextResult{}, err
			}
		}
		day, err = saveNext(ctx, log, day, payload, "integrating")
		if err != nil {
			return NextResult{}, err
		}
	}
	batch, err := log.Load(ctx, payload.Active, 0, configDigest)
	if err != nil {
		return NextResult{}, err
	}
	batch, err = ownNextRecord(ctx, log, batch)
	if err != nil {
		return NextResult{}, err
	}
	progress, err := nextPayload(batch)
	if err != nil {
		return NextResult{}, err
	}
	if progress.Date != date || progress.Active != batch.State.Run || progress.Generation != payload.Generation {
		return NextResult{}, errors.New("integration batch does not match its day")
	}
	if progress.PR > 0 {
		merged, err := g.integrationMerged(ctx, progress.PR, batch.Head, base)
		if err != nil {
			return NextResult{}, err
		}
		if merged {
			result := NextResult{Date: date, State: "done", PR: progress.PR, Head: batch.Head, Excluded: progress.Excluded}
			return result, finishNext(ctx, log, day, batch, progress)
		}
	}
	for _, candidate := range progress.Roster {
		if slices.Contains(progress.Completed, candidate.Number) || slices.Contains(progress.Excluded, candidate.Number) {
			continue
		}
		day, err = log.Renew(ctx, day)
		if err != nil {
			return NextResult{}, err
		}
		batch, err = log.Renew(ctx, batch)
		if err != nil {
			return NextResult{}, err
		}
		if _, err := g.Eligible(ctx, candidate.Number, candidate.Head); err != nil {
			if errors.Is(err, ErrNotReady) {
				progress.Excluded = append(progress.Excluded, candidate.Number)
				batch, err = saveNext(ctx, log, batch, progress, "integrating")
				if err != nil {
					return NextResult{}, err
				}
				continue
			}
			return NextResult{}, err
		}
		merged, _, err := log.Merge(ctx, batch, candidate.Head)
		if errors.Is(err, journal.ErrMergeConflict) {
			progress.Excluded = append(progress.Excluded, candidate.Number)
		} else if err != nil {
			return NextResult{}, err
		} else {
			batch = merged
			progress.Completed = append(progress.Completed, candidate.Number)
		}
		batch, err = saveNext(ctx, log, batch, progress, "integrating")
		if err != nil {
			return NextResult{}, err
		}
		day, err = log.Renew(ctx, day)
		if err != nil {
			return NextResult{}, err
		}
	}
	stale := false
	for _, candidate := range progress.Roster {
		if !slices.Contains(progress.Completed, candidate.Number) {
			continue
		}
		if _, err := g.Eligible(ctx, candidate.Number, candidate.Head); err != nil {
			if !errors.Is(err, ErrNotReady) {
				return NextResult{}, err
			}
			stale = true
			break
		}
	}
	if stale {
		return g.rebuildNext(ctx, log, day, batch, progress, date)
	}
	if len(progress.Completed) == 0 {
		if err := finishNext(ctx, log, day, batch, progress); err != nil {
			return NextResult{}, err
		}
		return NextResult{Date: date, State: "no_mergeable_candidates", Excluded: progress.Excluded}, nil
	}
	if progress.PR == 0 {
		var existing []struct {
			Number int `json:"number"`
		}
		if _, err := g.read(ctx, "/pulls?state=all&head="+url.QueryEscape(strings.Split(g.repo, "/")[0]+":mint/"+batch.State.Run)+"&base="+url.QueryEscape(base), &existing); err != nil {
			return NextResult{}, err
		}
		if len(existing) > 1 {
			return NextResult{}, errors.New("date-keyed integration has ambiguous pull requests")
		}
		if len(existing) == 1 {
			progress.PR = existing[0].Number
		} else {
			response, err := g.api.Request(ctx, http.MethodPost, g.prefix()+"/pulls", map[string]any{
				"title": "Mint integration " + date, "head": "mint/" + batch.State.Run, "base": base, "draft": false,
				"body": "Date-keyed integration of exact approved heads using true merge commits. Native review and checks are required.",
			})
			if err != nil {
				return NextResult{}, err
			}
			var pull struct {
				Number int `json:"number"`
			}
			if response == nil || json.Unmarshal(response.Body, &pull) != nil || pull.Number <= 0 {
				return NextResult{}, errors.New("integration pull request identity is invalid")
			}
			progress.PR = pull.Number
		}
		batch, err = saveNext(ctx, log, batch, progress, "waiting")
		if err != nil {
			return NextResult{}, err
		}
	}
	result := NextResult{Date: date, State: "waiting", PR: progress.PR, Head: batch.Head, Excluded: progress.Excluded}
	green, err := g.Checks(ctx, batch.Head)
	if err != nil || !green {
		return result, err
	}
	pull, err := g.Eligible(ctx, progress.PR, batch.Head)
	if errors.Is(err, ErrNotReady) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	for _, candidate := range progress.Roster {
		if !slices.Contains(progress.Completed, candidate.Number) {
			continue
		}
		if _, err := g.Eligible(ctx, candidate.Number, candidate.Head); err != nil {
			if errors.Is(err, ErrNotReady) {
				return g.rebuildNext(ctx, log, day, batch, progress, date)
			}
			return result, err
		}
	}
	day, err = log.Renew(ctx, day)
	if err != nil {
		return result, err
	}
	batch, err = log.Renew(ctx, batch)
	if err != nil {
		return result, err
	}
	pull, err = g.Eligible(ctx, progress.PR, batch.Head)
	if errors.Is(err, ErrNotReady) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	green, err = g.Checks(ctx, batch.Head)
	if err != nil || !green {
		return result, err
	}
	response, err := g.api.Request(ctx, http.MethodPut, g.prefix()+fmt.Sprintf("/pulls/%d/merge", progress.PR),
		map[string]string{"sha": pull.Head, "merge_method": "merge"})
	if err != nil {
		return result, err
	}
	var confirmation struct {
		Merged bool `json:"merged"`
	}
	if response == nil || json.Unmarshal(response.Body, &confirmation) != nil || !confirmation.Merged {
		return result, errors.New("GitHub did not confirm the pinned integration merge")
	}
	result.State = "done"
	return result, finishNext(ctx, log, day, batch, progress)
}

func (g *GitHub) rebuildNext(ctx context.Context, log *journal.Journal, day, batch journal.Record, progress nextState, date string) (NextResult, error) {
	if progress.PR > 0 {
		if _, err := g.api.Request(ctx, "PATCH", g.prefix()+fmt.Sprintf("/pulls/%d", progress.PR),
			map[string]string{"state": "closed"}); err != nil {
			return NextResult{}, err
		}
	}
	if _, err := saveNext(ctx, log, batch, progress, "superseded"); err != nil {
		return NextResult{}, err
	}
	progress.Active = ""
	progress.Roster, progress.Completed, progress.Excluded = nil, nil, nil
	stage := "rebuilding"
	if progress.Generation >= 16 {
		stage = "exhausted"
	} else {
		progress.Generation++
	}
	if _, err := saveNext(ctx, log, day, progress, stage); err != nil {
		return NextResult{}, err
	}
	if stage == "exhausted" {
		return NextResult{Date: date, State: stage}, errors.New("integration exhausted its rebuild budget")
	}
	return NextResult{Date: date, State: stage}, nil
}
