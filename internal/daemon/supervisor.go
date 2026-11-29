package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/source"
)

type Worker interface {
	Run(context.Context, Job) (string, error)
}

const pendingBudget = 10_000

func stopsThread(event core.Event) bool {
	if event.Kind != "issue" && event.Kind != "pr" {
		return false
	}
	if event.Attrs["state"] == "closed" {
		return true
	}
	var labels []string
	return json.Unmarshal([]byte(event.Attrs["labels"]), &labels) == nil &&
		(slices.Contains(labels, "mint:stop") || slices.Contains(labels, "mint:hold"))
}

type Options struct {
	Worker    Worker
	Config    *config.Config
	Sources   map[string]source.Source
	Reconcile func(context.Context, string) error
	Report    func(string, error)
	Initial   []Job
	PollEvery time.Duration
}

type Status struct {
	Updated time.Time `json:"updated"`
	Key     string    `json:"key"`
	State   string    `json:"state"`
	Project string    `json:"project"`
	Flow    string    `json:"flow"`
}

type completion struct {
	err   error
	state string
	job   Job
}

type Supervisor struct {
	queue   chan Job
	status  map[string]Status
	options Options
	mu      sync.Mutex
	running bool
}

func New(options Options) (*Supervisor, error) {
	if options.Config == nil || options.Config.Version != config.DaemonVersion || options.Worker == nil ||
		len(options.Sources) == 0 || len(options.Sources) > 256 {
		return nil, errors.New("daemon requires split-plane configuration, sources and a worker")
	}
	for project, provider := range options.Sources {
		if _, exists := options.Config.Projects[project]; !exists || provider == nil {
			return nil, errors.New("daemon source has an unknown project")
		}
		if len(options.Initial) > pendingBudget {
			return nil, errors.New("daemon initial-job budget exhausted")
		}
		for _, job := range options.Initial {
			if _, exists := options.Config.Projects[job.Project]; !exists {
				return nil, errors.New("daemon recovery job has an unknown project")
			}
			if _, exists := options.Config.Flows[job.Flow]; !exists || job.Key == "" || !job.Event.Verified {
				return nil, errors.New("daemon recovery job has an invalid flow or provenance")
			}
		}
	}
	if options.PollEvery == 0 {
		options.PollEvery = time.Minute
	}
	if options.PollEvery < time.Second {
		return nil, errors.New("daemon polling interval must be at least one second")
	}
	return &Supervisor{options: options, queue: make(chan Job, 256), status: make(map[string]Status)}, nil
}

func (s *Supervisor) Status() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]Status, 0, len(s.status))
	for _, status := range s.status {
		result = append(result, status)
	}
	slices.SortFunc(result, func(a, b Status) int {
		if a.Key < b.Key {
			return -1
		}
		if a.Key > b.Key {
			return 1
		}
		return 0
	})
	return result
}

func (s *Supervisor) set(job Job, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.status) >= 10_000 {
		for key, status := range s.status {
			if status.State == "done" || status.State == "failed" {
				delete(s.status, key)
			}
		}
	}
	s.status[job.Key] = Status{Key: job.Key, Project: job.Project, Flow: job.Flow, State: state, Updated: time.Now().UTC()}
}

func (s *Supervisor) report(project string, err error) {
	if err != nil && s.options.Report != nil {
		s.options.Report(project, err)
	}
}

func (s *Supervisor) poll(ctx context.Context, project string, provider source.Source) {
	delay := time.Duration(0)
	for {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		batch, err := provider.Poll(ctx)
		if err != nil {
			s.report(project, err)
			delay = min(max(delay*2, s.options.PollEvery), 30*time.Minute)
			if rate, ok := errors.AsType[core.ErrRateLimited](err); ok {
				delay = max(delay, rate.RetryAfter)
			}
			continue
		}
		delay = max(s.options.PollEvery, batch.PollAfter)
		for _, event := range batch.Events {
			jobs, err := Route(s.options.Config, project, event)
			if err != nil {
				s.report(project, err)
				continue
			}
			if stopsThread(event) {
				select {
				case s.queue <- Job{Project: project, Event: event}:
				case <-ctx.Done():
					return
				}
				continue
			}
			for _, job := range jobs {
				select {
				case s.queue <- job:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

func (s *Supervisor) Run(ctx context.Context) error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return errors.New("daemon supervisor cannot be reused")
	}
	s.running = true
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var group sync.WaitGroup
	for project, provider := range s.options.Sources {
		group.Go(func() { s.poll(ctx, project, provider) })
	}
	done := make(chan completion, 256)
	reconciled := make(chan string, len(s.options.Sources))
	reconciling := make(map[string]bool)
	var fatal error
	active := make(map[string]Job)
	cancellations := make(map[string]context.CancelFunc)
	parked := make(map[string]Job)
	retryAt := make(map[string]time.Time)
	retryDelay := make(map[string]time.Duration)
	blocked := make(map[string]bool)
	projects, repositories, runtimes := make(map[string]int), make(map[string]int), make(map[string]int)
	var pending []Job
	enqueue := func(job Job) error {
		for index := range pending {
			if pending[index].Key == job.Key {
				pending[index] = job
				return nil
			}
		}
		if len(pending)+len(parked) >= pendingBudget {
			return errors.New("daemon pending-job budget exhausted")
		}
		pending = append(pending, job)
		s.set(job, "queued")
		return nil
	}
	for _, job := range s.options.Initial {
		if err := enqueue(job); err != nil {
			cancel()
			group.Wait()
			return err
		}
	}
	lastTick := time.Now().Add(-time.Minute)
	scheduled, err := scheduledJobs(s.options.Config, lastTick, time.Now())
	if err != nil {
		cancel()
		group.Wait()
		return err
	}
	for _, job := range scheduled {
		if err := enqueue(job); err != nil {
			cancel()
			group.Wait()
			return err
		}
	}
	lastTick = time.Now()
	for _, job := range pending {
		s.set(job, "queued")
	}
	ticker := time.NewTicker(s.options.PollEvery)
	defer ticker.Stop()
	limit := max(1, s.options.Config.Limits.MaxConcurrentRuns)
	repoLimit := max(1, s.options.Config.Limits.PerRepo)
	launch := func(job Job) {
		jobCtx, jobCancel := context.WithCancel(ctx)
		cancellations[job.Key] = jobCancel
		project := s.options.Config.Projects[job.Project]
		active[job.Key] = job
		projects[job.Project]++
		repositories[project.Repo]++
		runtimes[project.RunsOn]++
		s.set(job, "working")
		group.Go(func() {
			defer jobCancel()
			state, err := s.options.Worker.Run(jobCtx, job)
			done <- completion{job: job, state: state, err: err}
		})
	}
	drain := func() {
		for index := 0; index < len(pending) && len(active) < limit; {
			job := pending[index]
			project := s.options.Config.Projects[job.Project]
			projectLimit := s.options.Config.Limits.PerProject[job.Project]
			runtimeLimit := s.options.Config.Limits.PerRuntime[project.RunsOn]
			if _, busy := active[job.Key]; busy || (projectLimit > 0 && projects[job.Project] >= projectLimit) ||
				repositories[project.Repo] >= repoLimit || (runtimeLimit > 0 && runtimes[project.RunsOn] >= runtimeLimit) {
				index++
				continue
			}
			pending = append(pending[:index], pending[index+1:]...)
			delete(parked, job.Key)
			launch(job)
		}
	}
	for {
		drain()
		select {
		case <-ctx.Done():
			cancel()
			// Completion sends remain bounded by the maximum number of active jobs.
			for len(active) != 0 {
				finished := <-done
				delete(active, finished.job.Key)
				delete(cancellations, finished.job.Key)
				s.set(finished.job, "canceled")
			}
			group.Wait()
			return fatal
		case job := <-s.queue:
			thread := job.Project + ":" + job.Event.Thread.Key
			if stopsThread(job.Event) {
				if len(blocked) >= pendingBudget && !blocked[thread] {
					fatal = errors.New("daemon stopped-thread budget exhausted")
					cancel()
					continue
				}
				blocked[thread] = true
				for key, current := range active {
					if current.Project == job.Project && current.Event.Thread == job.Event.Thread {
						cancellations[key]()
					}
				}
				pending = slices.DeleteFunc(pending, func(current Job) bool {
					matches := current.Project == job.Project && current.Event.Thread == job.Event.Thread
					if matches {
						s.set(current, "stopped")
					}
					return matches
				})
				for key, current := range parked {
					if current.Project == job.Project && current.Event.Thread == job.Event.Thread {
						delete(parked, key)
						delete(retryAt, key)
						delete(retryDelay, key)
						s.set(current, "stopped")
					}
				}
				continue
			}
			if job.Event.Attrs["state"] == "open" {
				delete(blocked, thread)
			}
			if blocked[thread] {
				continue
			}
			if current, waiting := parked[job.Key]; waiting && !retryAt[job.Key].IsZero() {
				if job.Run == "" {
					job.Run = current.Run
				}
				parked[job.Key] = job
				continue
			}
			if err := enqueue(job); err != nil {
				fatal = err
				s.report(job.Project, fatal)
				cancel()
			}
		case finished := <-done:
			project := s.options.Config.Projects[finished.job.Project]
			delete(active, finished.job.Key)
			delete(cancellations, finished.job.Key)
			projects[finished.job.Project]--
			repositories[project.Repo]--
			runtimes[project.RunsOn]--
			if finished.state == "" {
				finished.state = "failed"
			}
			if blocked[finished.job.Project+":"+finished.job.Event.Thread.Key] {
				finished.state = "stopped"
			}
			s.set(finished.job, finished.state)
			s.report(finished.job.Project, finished.err)
			if finished.state != "retry" {
				delete(retryAt, finished.job.Key)
				delete(retryDelay, finished.job.Key)
			}
			if finished.state == "input_required" || finished.state == "retry" {
				if finished.state == "retry" {
					pending = slices.DeleteFunc(pending, func(job Job) bool {
						if job.Key != finished.job.Key {
							return false
						}
						if job.Run == "" {
							job.Run = finished.job.Run
						}
						finished.job = job
						return true
					})
					delay := s.options.PollEvery
					if previous := retryDelay[finished.job.Key]; previous > 0 {
						delay = min(previous, 15*time.Minute) * 2
					}
					delay = min(delay, 30*time.Minute)
					if requested, ok := core.RetryDelay(finished.err); ok {
						delay = max(delay, requested)
					}
					retryDelay[finished.job.Key] = min(delay, 30*time.Minute)
					retryAt[finished.job.Key] = time.Now().Add(delay)
				} else if slices.ContainsFunc(pending, func(job Job) bool { return job.Key == finished.job.Key }) {
					continue
				}
				if len(pending)+len(parked) >= pendingBudget {
					fatal = errors.New("daemon parked-job budget exhausted")
					cancel()
					continue
				}
				parked[finished.job.Key] = finished.job
			}
		case <-ticker.C:
			now := time.Now()
			scheduled, err := scheduledJobs(s.options.Config, lastTick, now)
			if err != nil {
				fatal = err
				cancel()
				continue
			}
			for _, job := range scheduled {
				if err := enqueue(job); err != nil {
					fatal = err
					cancel()
					break
				}
			}
			lastTick = now
			for key, job := range parked {
				if retryAt[key].After(now) {
					continue
				}
				delete(parked, key)
				delete(retryAt, key)
				if err := enqueue(job); err != nil {
					fatal = err
					cancel()
					break
				}
			}
			if s.options.Reconcile != nil {
				for project := range s.options.Sources {
					if reconciling[project] {
						continue
					}
					reconciling[project] = true
					group.Go(func() {
						s.report(project, s.options.Reconcile(ctx, project))
						reconciled <- project
					})
				}
			}
		case project := <-reconciled:
			delete(reconciling, project)
		}
	}
}
