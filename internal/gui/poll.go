package gui

import (
	"slices"
	"time"

	"tailfile.local/internal/agent"
)

const (
	PollIntervalActive = time.Second
	PollIntervalIdle   = 5 * time.Second
	PollNodesIdle      = 13 * time.Second
)

type pollSnapshot struct {
	valid      bool
	offline    bool
	offlineErr string
	nodes      []agent.NodeInfo
	transfers  []agent.Transfer
	jobs       []agent.Job
}

// HasActiveWork reports whether any transfer/job is queued, running, or waiting on a conflict,
// or whether the GUI is currently offline waiting to reconnect.
func (s *Session) HasActiveWork() bool {
	if s.Offline || s.ActiveConflict() != nil {
		return true
	}
	return hasActiveWorkSlices(s.Transfers, s.Jobs)
}

func (s *Session) pollIntervals() (idle, active time.Duration) {
	idle = s.idlePollInterval
	if idle <= 0 {
		idle = PollIntervalIdle
	}
	active = s.activePollInterval
	if active <= 0 {
		active = PollIntervalActive
	}
	return idle, active
}

// PollInterval returns the background poll cadence for the current session state.
func (s *Session) PollInterval() time.Duration {
	idle, active := s.pollIntervals()
	if s.HasActiveWork() {
		return active
	}
	return idle
}

func (s *Session) bgPollerStarted() bool {
	s.pollMu.Lock()
	started := s.pollBgStarted
	s.pollMu.Unlock()
	return started
}

// StartBackgroundPoller runs a single adaptive polling loop owned by s.ctx for live windows.
func (s *Session) StartBackgroundPoller(visible bool) {
	if s.Client == nil {
		return
	}
	s.pollMu.Lock()
	s.pollVisible = visible
	if s.pollBgStarted {
		s.pollMu.Unlock()
		s.notifyPoller()
		return
	}
	s.pollBgStarted = true
	s.pollMu.Unlock()

	go s.runBackgroundPoller()
}

// SetWindowVisible updates whether the live desktop window is visible to the user,
// pausing the background poller while minimized, hidden, or closed to the tray.
func (s *Session) SetWindowVisible(visible bool) {
	s.pollMu.Lock()
	changed := s.pollVisible != visible
	s.pollVisible = visible
	s.pollMu.Unlock()
	if changed {
		s.notifyPoller()
	}
}

func (s *Session) notifyPoller() {
	if s.pollNotifyCh == nil {
		return
	}
	select {
	case s.pollNotifyCh <- struct{}{}:
	default:
	}
}

func (s *Session) runBackgroundPoller() {
	for {
		if s.ctx.Err() != nil {
			return
		}
		idle, active := s.pollIntervals()
		s.pollMu.Lock()
		visible := s.pollVisible
		interval := idle
		if s.pollActiveWork {
			interval = active
		}
		s.pollMu.Unlock()

		if !visible {
			select {
			case <-s.ctx.Done():
				return
			case <-s.pollNotifyCh:
				continue
			}
		}

		timer := time.NewTimer(interval)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-s.pollNotifyCh:
			timer.Stop()
			continue
		case <-timer.C:
			s.PollTick(false)
		}
	}
}

func (s *Session) recordPollBaseline() {
	snap := pollSnapshot{
		valid:      true,
		offline:    s.Offline,
		offlineErr: s.OfflineErr,
		nodes:      cloneNodeInfos(s.Nodes),
		transfers:  cloneTransfers(s.Transfers),
		jobs:       cloneJobs(s.Jobs),
	}
	activeWork := snapHasActiveWork(snap)
	hasHold := len(s.ConflictHold) > 0

	s.pollMu.Lock()
	s.pollSnap = snap
	s.pollSnapGen++
	prevActive := s.pollActiveWork
	s.pollActiveWork = activeWork
	s.pollOffline = s.Offline
	s.pollLastNodesAt = s.nowFn()
	s.pollHasHold = hasHold
	s.pollMu.Unlock()

	if prevActive != activeWork {
		s.notifyPoller()
	}
}

func (s *Session) syncPollState(invalidateSnap bool) {
	activeWork := s.HasActiveWork()
	hasHold := len(s.ConflictHold) > 0

	s.pollMu.Lock()
	if invalidateSnap {
		s.pollSnap.valid = false
		s.pollSnapGen++
	}
	prevActive := s.pollActiveWork
	s.pollActiveWork = activeWork
	s.pollOffline = s.Offline
	s.pollHasHold = hasHold
	s.pollMu.Unlock()

	if prevActive != activeWork {
		s.notifyPoller()
	}
}

func isActiveJobStatus(status string) bool {
	switch status {
	case "queued", "running", "conflict":
		return true
	default:
		return false
	}
}

func hasActiveWorkSlices(transfers []agent.Transfer, jobs []agent.Job) bool {
	for i := range transfers {
		if isActiveJobStatus(transfers[i].Job.Status) {
			return true
		}
	}
	for i := range jobs {
		if isActiveJobStatus(jobs[i].Status) {
			return true
		}
	}
	return false
}

func snapHasActiveWork(snap pollSnapshot) bool {
	return snap.offline || hasActiveWorkSlices(snap.transfers, snap.jobs)
}

func samePollSnapshot(a, b pollSnapshot) bool {
	if a.valid != b.valid || a.offline != b.offline || a.offlineErr != b.offlineErr {
		return false
	}
	if len(a.nodes) != len(b.nodes) || len(a.transfers) != len(b.transfers) || len(a.jobs) != len(b.jobs) {
		return false
	}
	for i := range a.nodes {
		if !sameNodeInfo(a.nodes[i], b.nodes[i]) {
			return false
		}
	}
	for i := range a.transfers {
		if !sameTransfer(a.transfers[i], b.transfers[i]) {
			return false
		}
	}
	for i := range a.jobs {
		if !sameJob(a.jobs[i], b.jobs[i]) {
			return false
		}
	}
	return true
}

func sameNodeInfo(a, b agent.NodeInfo) bool {
	return a.ID == b.ID &&
		a.Name == b.Name &&
		a.OS == b.OS &&
		a.Online == b.Online &&
		a.AgentOK == b.AgentOK &&
		a.AgentURL == b.AgentURL &&
		a.Login == b.Login &&
		a.Self == b.Self &&
		a.ReadOnly == b.ReadOnly &&
		slices.Equal(a.ReadRoots, b.ReadRoots) &&
		slices.Equal(a.Addrs, b.Addrs)
}

func sameTransfer(a, b agent.Transfer) bool {
	return a.ID == b.ID &&
		a.Mode == b.Mode &&
		a.FromNode == b.FromNode &&
		a.FromPath == b.FromPath &&
		a.ToNode == b.ToNode &&
		a.ToPath == b.ToPath &&
		a.RunnerNode == b.RunnerNode &&
		sameJob(a.Job, b.Job)
}

func sameJob(a, b agent.Job) bool {
	return a.ID == b.ID &&
		a.Mode == b.Mode &&
		a.Status == b.Status &&
		a.SrcPath == b.SrcPath &&
		slices.Equal(a.Sources, b.Sources) &&
		a.DestPath == b.DestPath &&
		a.SrcBaseURL == b.SrcBaseURL &&
		a.DestBaseURL == b.DestBaseURL &&
		a.BytesTotal == b.BytesTotal &&
		a.BytesDone == b.BytesDone &&
		a.FilesTotal == b.FilesTotal &&
		a.FilesDone == b.FilesDone &&
		a.Current == b.Current &&
		a.CurrentUpload == b.CurrentUpload &&
		slices.Equal(a.DonePaths, b.DonePaths) &&
		slices.Equal(a.Stamps, b.Stamps) &&
		a.UseRoots == b.UseRoots &&
		slices.Equal(a.ReadRoots, b.ReadRoots) &&
		slices.Equal(a.WriteRoots, b.WriteRoots) &&
		a.Error == b.Error &&
		sameFileConflict(a.Conflict, b.Conflict) &&
		a.ConflictPolicy == b.ConflictPolicy &&
		sameStringMap(a.ConflictChoices, b.ConflictChoices) &&
		a.Created.Equal(b.Created) &&
		a.Updated.Equal(b.Updated)
}

func sameFileConflict(a, b *agent.FileConflict) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func sameStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func cloneNodeInfos(src []agent.NodeInfo) []agent.NodeInfo {
	if len(src) == 0 {
		return nil
	}
	out := make([]agent.NodeInfo, len(src))
	for i, n := range src {
		n.ReadRoots = slices.Clone(n.ReadRoots)
		n.Addrs = slices.Clone(n.Addrs)
		out[i] = n
	}
	return out
}

func cloneTransfers(src []agent.Transfer) []agent.Transfer {
	if len(src) == 0 {
		return nil
	}
	out := make([]agent.Transfer, len(src))
	for i, t := range src {
		t.Job = cloneJob(t.Job)
		out[i] = t
	}
	return out
}

func cloneJobs(src []agent.Job) []agent.Job {
	if len(src) == 0 {
		return nil
	}
	out := make([]agent.Job, len(src))
	for i, j := range src {
		out[i] = cloneJob(j)
	}
	return out
}

func cloneJob(j agent.Job) agent.Job {
	j.Sources = slices.Clone(j.Sources)
	j.DonePaths = slices.Clone(j.DonePaths)
	j.Stamps = slices.Clone(j.Stamps)
	j.ReadRoots = slices.Clone(j.ReadRoots)
	j.WriteRoots = slices.Clone(j.WriteRoots)
	if j.Conflict != nil {
		cp := *j.Conflict
		j.Conflict = &cp
	}
	if len(j.ConflictChoices) > 0 {
		m := make(map[string]string, len(j.ConflictChoices))
		for k, v := range j.ConflictChoices {
			m[k] = v
		}
		j.ConflictChoices = m
	} else {
		j.ConflictChoices = nil
	}
	return j
}
