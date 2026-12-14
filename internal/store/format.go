package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// The on-disk format is versioned independently of the CLI status JSON.
// Version 1 encodes single-builder queues. Version 2 adds isolated jobs,
// per-slot identity and ownership, and interrupted pool setup evidence.
// Version 3 adds snapshot requests in either builder layout.
const (
	StateFormat      = "xcodequeue-state"
	poolStateVersion = 2
	StateVersion     = 3
)

const corruptHint = "The file was left unchanged. Run xq doctor, confirm no build " +
	"process is still running, then restore the file from a backup or move it " +
	"aside and run xq init. Moving it aside discards queue history and recovery evidence."

// StateError reports state that cannot be used safely. It wraps
// ports.ErrInvalidState, so callers can match it with errors.Is.
type StateError struct {
	Path   string
	Reason string
	Hint   string
}

func (e *StateError) Error() string {
	msg := ports.ErrInvalidState.Error()
	if e.Path != "" {
		msg += ": " + e.Path
	}
	msg += ": " + e.Reason
	if e.Hint != "" {
		msg += ". " + e.Hint
	}
	return msg
}

func (e *StateError) Unwrap() error { return ports.ErrInvalidState }

func corrupt(format string, args ...any) error {
	return &StateError{Reason: fmt.Sprintf(format, args...), Hint: corruptHint}
}

// state is the in-memory form of one committed revision.
type state struct {
	pool         bool
	revision     uint64
	nextSequence uint64
	snap         model.QueueSnapshot

	// Only admission advances nextSequence. Remember the value read under
	// the transaction lock so other transitions can use the space reserved
	// for existing jobs. This is never part of the on-disk schema.
	loadedNextSequence uint64
}

func (st *state) admitting() bool {
	return st.loadedNextSequence != 0 && st.nextSequence != st.loadedNextSequence
}

type stateDoc struct {
	Format           string          `json:"format"`
	Version          int             `json:"version"`
	Revision         uint64          `json:"revision"`
	NextSequence     uint64          `json:"next_sequence"`
	Registration     registrationDoc `json:"registration"`
	Paused           bool            `json:"paused"`
	CheckoutVerified bool            `json:"checkout_verified"`
	Active           *leaseDoc       `json:"active,omitempty"`
	Maintenance      *maintenanceDoc `json:"maintenance,omitempty"`
	Block            *blockDoc       `json:"block,omitempty"`
	Slots            []slotDoc       `json:"slots,omitempty"`
	Jobs             []jobDoc        `json:"jobs"`
}

type slotDoc struct {
	Identity         model.WorktreeIdentity `json:"identity"`
	CheckoutVerified bool                   `json:"checkout_verified"`
	Active           *leaseDoc              `json:"active,omitempty"`
	Block            *blockDoc              `json:"block,omitempty"`
}

type registrationDoc struct {
	RepositoryID string `json:"repository_id"`
	GitCommonDir string `json:"git_common_dir"`
	MainWorktree string `json:"main_worktree"`
	StateDir     string `json:"state_dir"`
	BuilderMode  string `json:"builder_mode"`
	BuilderPath  string `json:"builder_path"`
}

type jobDoc struct {
	ID                string               `json:"id"`
	Sequence          uint64               `json:"sequence"`
	Request           requestDoc           `json:"request"`
	Phase             string               `json:"phase,omitempty"`
	Outcome           string               `json:"outcome,omitempty"`
	AdmittedAt        time.Time            `json:"admitted_at"`
	ClaimedAt         *time.Time           `json:"claimed_at,omitempty"`
	StartedAt         *time.Time           `json:"started_at,omitempty"`
	ExitedAt          *time.Time           `json:"exited_at,omitempty"`
	FinishedAt        *time.Time           `json:"finished_at,omitempty"`
	LastOutputAt      *time.Time           `json:"last_output_at,omitempty"`
	CancelRequestedAt *time.Time           `json:"cancel_requested_at,omitempty"`
	ExitCode          *int                 `json:"exit_code,omitempty"`
	Diagnostic        *diagnosticDoc       `json:"diagnostic,omitempty"`
	AssetDiagnostics  []assetDiagnosticDoc `json:"asset_diagnostics,omitempty"`
}

type requestDoc struct {
	Isolated      bool     `json:"isolated,omitempty"`
	SourceMode    string   `json:"source_mode,omitempty"`
	RequestID     string   `json:"request_id,omitempty"`
	Worktree      string   `json:"worktree"`
	WorkingDir    string   `json:"working_dir"`
	Commit        string   `json:"commit"`
	Branch        string   `json:"branch"`
	Argv          []string `json:"argv"`
	WaitTimeoutNS int64    `json:"wait_timeout_ns"`
	RunTimeoutNS  int64    `json:"run_timeout_ns"`
}

type diagnosticDoc struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

type assetDiagnosticDoc struct {
	Path     string `json:"path"`
	ObjectID string `json:"object_id"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Hint     string `json:"hint,omitempty"`
}

type leaseDoc struct {
	Token   string     `json:"token"`
	JobID   string     `json:"job_id"`
	Journal journalDoc `json:"journal"`
}

type journalDoc struct {
	SavedCheckout  *savedCheckoutDoc `json:"saved_checkout,omitempty"`
	StageStarted   bool              `json:"stage_started"`
	LaunchPending  bool              `json:"launch_pending"`
	Process        *processDoc       `json:"process,omitempty"`
	ProcessStopped bool              `json:"process_stopped"`
}

type savedCheckoutDoc struct {
	Commit    string `json:"commit"`
	BranchRef string `json:"branch_ref"`
}

type processDoc struct {
	PID     int    `json:"pid"`
	GroupID int    `json:"group_id"`
	StartID string `json:"start_id"`
}

type maintenanceDoc struct {
	PoolSetupLock *model.FileIdentity `json:"pool_setup_lock,omitempty"`
	Token         string              `json:"token"`
	Owner         processDoc          `json:"owner"`
}

type blockDoc struct {
	Shared      bool            `json:"shared,omitempty"`
	Token       string          `json:"token"`
	Diagnostic  diagnosticDoc   `json:"diagnostic"`
	Active      *leaseDoc       `json:"active,omitempty"`
	Maintenance *maintenanceDoc `json:"maintenance,omitempty"`
}

func encodeState(st *state) ([]byte, error) {
	if err := validateState(st); err != nil {
		// Never persist a state that this package would refuse to load.
		return nil, fmt.Errorf("refusing to write: %w", err)
	}
	s := &st.snap
	doc := stateDoc{
		Format:       StateFormat,
		Version:      1,
		Revision:     st.revision,
		NextSequence: st.nextSequence,
		Registration: registrationDoc{
			RepositoryID: s.Registration.Repository.ID,
			GitCommonDir: s.Registration.Repository.GitCommonDir,
			MainWorktree: s.Registration.Repository.MainWorktree,
			StateDir:     s.Registration.Repository.StateDir,
			BuilderMode:  string(s.Registration.Builder.Mode),
			BuilderPath:  s.Registration.Builder.Path,
		},
		Paused:      s.Paused,
		Maintenance: maintenanceToDoc(s.Maintenance),
		Jobs:        make([]jobDoc, 0, len(s.Jobs)),
	}
	if st.pool {
		doc.Version = poolStateVersion
		for _, slot := range s.Slots {
			doc.Slots = append(doc.Slots, slotDoc{
				Identity: slot.Identity, CheckoutVerified: slot.CheckoutVerified,
				Active: leaseToDoc(slot.Active), Block: blockToDoc(slot.Block),
			})
		}
	} else {
		slot := s.Slots[0]
		doc.CheckoutVerified = slot.CheckoutVerified
		doc.Active = leaseToDoc(slot.Active)
		doc.Block = blockToDoc(slot.Block)
		if hasPoolSetup(doc.Maintenance, doc.Block) {
			doc.Version = poolStateVersion
		}
	}
	for i := range s.Jobs {
		if s.Jobs[i].Request.SourceMode != "" {
			doc.Version = StateVersion
		}
		doc.Jobs = append(doc.Jobs, jobToDoc(&s.Jobs[i]))
	}
	return marshalState(doc, st.admitting())
}

const (
	prettyStateLimit = 1 << 20
	// Keep room for lease journals, recovery blocks and other transitions
	// even when the queue contains mostly finished history. Reserve extra
	// for each outstanding job's timestamps and bounded asset diagnostics.
	transitionReserve    = 2 << 20
	unfinishedJobReserve = 32 << 10
)

func marshalState(doc stateDoc, admitting bool) ([]byte, error) {
	var compact bytes.Buffer
	enc := json.NewEncoder(&compact)
	// A compact, valid state can contain many literal '<', '>' and '&'
	// characters. Escaping these for HTML can push a rewrite over the limit.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	limit := maxStateLen
	if admitting {
		limit -= transitionReserve
		for i := range doc.Jobs {
			if doc.Jobs[i].Outcome == "" {
				limit -= unfinishedJobReserve
			}
		}
	}
	data := compact.Bytes()
	if len(data) == limit+1 {
		// Encode adds an optional newline. A document may fit exactly.
		data = bytes.TrimSuffix(data, []byte{'\n'})
	}
	if len(data) > limit {
		if admitting {
			return nil, fmt.Errorf("%w: admission would leave too little room for unfinished jobs within the %d MiB queue state limit. "+
				"Let pending jobs finish or reduce the request size. Queue history is unchanged", ports.ErrInvalidTransition, maxStateLen>>20)
		}
		return nil, fmt.Errorf("%w: write would exceed the %d MiB queue state limit. The previous state was left unchanged",
			ports.ErrInvalidTransition, maxStateLen>>20)
	}
	if len(data) <= prettyStateLimit {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, data, "", "  "); err != nil {
			return nil, err
		}
		if pretty.Len() <= min(prettyStateLimit, limit) {
			return pretty.Bytes(), nil
		}
	}
	return data, nil
}

// Inspect the version independently on a decoding failure, so an unknown
// field from a future release still yields the appropriate upgrade guidance.
// Valid snapshots avoid this second scan of the entire history.
func stateSchemaError(data []byte, decodeErr error) error {
	var probe struct {
		Format  *string `json:"format"`
		Version *int    `json:"version"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return corrupt("the state file is not valid JSON (%v)", err)
	}
	if probe.Format == nil || *probe.Format != StateFormat {
		return corrupt("the file is not XcodeQueue state (missing or unexpected format marker)")
	}
	switch {
	case probe.Version == nil:
		return corrupt("the state file has no version")
	case *probe.Version > StateVersion:
		return &StateError{
			Reason: fmt.Sprintf("state version %d is newer than supported version %d", *probe.Version, StateVersion),
			Hint:   "The file was left unchanged. Use the xq release that wrote it, or upgrade xq.",
		}
	case *probe.Version < 1:
		return &StateError{
			Reason: fmt.Sprintf("state version %d is not supported (supported versions 1 through %d)", *probe.Version, StateVersion),
			Hint:   corruptHint,
		}
	}
	return corrupt("the state file does not match version %d (%v)", *probe.Version, decodeErr)
}

func decodeState(data []byte) (*state, error) {
	// Override the two required header fields on input. Decoding null into
	// a scalar silently retains any earlier value of a repeated JSON key.
	var input struct {
		stateDoc
		Format  *string `json:"format"`
		Version *int    `json:"version"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil || input.Format == nil || *input.Format != StateFormat ||
		input.Version == nil || *input.Version < 1 || *input.Version > StateVersion {
		return nil, stateSchemaError(data, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, corrupt("the state file has trailing data")
	}
	doc := &input.stateDoc
	doc.Format, doc.Version = *input.Format, *input.Version

	poolSetup := hasPoolSetup(doc.Maintenance, doc.Block)
	for _, m := range []*maintenanceDoc{doc.Maintenance, blockMaintenance(doc.Block)} {
		if m != nil && m.PoolSetupLock != nil && m.PoolSetupLock.Inode == 0 {
			return nil, corrupt("pool setup requires a checkout lock identity")
		}
	}
	poolOwnership := doc.Slots != nil || poolSetup
	if (doc.Version == 1 && poolOwnership) || (doc.Version == poolStateVersion && !poolOwnership) {
		return nil, corrupt("state version disagrees with pool ownership or setup evidence")
	}
	st := &state{
		revision:           doc.Revision,
		nextSequence:       doc.NextSequence,
		loadedNextSequence: doc.NextSequence,
		pool:               doc.Slots != nil,
	}
	s := &st.snap
	s.Registration = model.Registration{
		Repository: model.Repository{
			ID:           doc.Registration.RepositoryID,
			GitCommonDir: doc.Registration.GitCommonDir,
			MainWorktree: doc.Registration.MainWorktree,
			StateDir:     doc.Registration.StateDir,
		},
		Builder: model.Builder{
			Mode: model.BuilderMode(doc.Registration.BuilderMode),
			Path: doc.Registration.BuilderPath,
		},
	}
	s.Paused = doc.Paused
	s.Maintenance = maintenanceFromDoc(doc.Maintenance)
	if st.pool {
		if doc.Active != nil || doc.Block != nil || doc.CheckoutVerified {
			return nil, corrupt("pool state contains single-builder ownership")
		}
		for _, slot := range doc.Slots {
			s.Slots = append(s.Slots, model.BuilderSlot{
				Identity: slot.Identity, CheckoutVerified: slot.CheckoutVerified,
				Active: leaseFromDoc(slot.Active), Block: blockFromDoc(slot.Block),
			})
		}
	} else {
		if doc.Slots != nil || (doc.Block != nil && doc.Block.Shared) {
			return nil, corrupt("single-builder state contains pool ownership")
		}
		s.Slots = []model.BuilderSlot{{
			CheckoutVerified: doc.CheckoutVerified, Active: leaseFromDoc(doc.Active), Block: blockFromDoc(doc.Block),
		}}
	}
	s.Jobs = make([]model.Job, 0, len(doc.Jobs))
	for i := range doc.Jobs {
		if doc.Version < StateVersion && doc.Jobs[i].Request.SourceMode != "" {
			return nil, corrupt("source modes require state version %d", StateVersion)
		}
		s.Jobs = append(s.Jobs, jobFromDoc(&doc.Jobs[i]))
	}
	if doc.Version == StateVersion && !s.HasSnapshots() {
		return nil, corrupt("state version %d requires a snapshot request", StateVersion)
	}
	if err := validateState(st); err != nil {
		return nil, err
	}
	return st, nil
}

func jobToDoc(j *model.Job) jobDoc {
	d := jobDoc{
		ID:       j.ID,
		Sequence: j.Sequence,
		Request: requestDoc{
			SourceMode:    string(j.Request.SourceMode),
			RequestID:     j.Request.RequestID,
			Isolated:      j.Request.Isolated,
			Worktree:      j.Request.Source.Worktree,
			WorkingDir:    j.Request.Source.WorkingDir,
			Commit:        j.Request.Source.Commit,
			Branch:        j.Request.Source.Branch,
			Argv:          append([]string{}, j.Request.Argv...),
			WaitTimeoutNS: int64(j.Request.WaitTimeout),
			RunTimeoutNS:  int64(j.Request.RunTimeout),
		},
		Phase:             string(j.Phase),
		Outcome:           string(j.Outcome),
		AdmittedAt:        j.AdmittedAt.UTC(),
		ClaimedAt:         utcPtr(j.ClaimedAt),
		StartedAt:         utcPtr(j.StartedAt),
		ExitedAt:          utcPtr(j.ExitedAt),
		FinishedAt:        utcPtr(j.FinishedAt),
		LastOutputAt:      utcPtr(j.LastOutputAt),
		CancelRequestedAt: utcPtr(j.CancelRequestedAt),
		ExitCode:          intPtr(j.ExitCode),
	}
	if j.Diagnostic != nil {
		diag := diagnosticDoc(*j.Diagnostic)
		d.Diagnostic = &diag
	}
	if n := len(j.AssetDiagnostics); n > 0 {
		d.AssetDiagnostics = make([]assetDiagnosticDoc, 0, n)
	}
	for _, a := range j.AssetDiagnostics {
		d.AssetDiagnostics = append(d.AssetDiagnostics, assetDiagnosticDoc{
			Path: a.Path, ObjectID: a.ObjectID, Code: a.Code, Message: a.Message, Hint: a.Hint,
		})
	}
	return d
}

func jobFromDoc(d *jobDoc) model.Job {
	j := model.Job{
		ID:       d.ID,
		Sequence: d.Sequence,
		Request: model.JobRequest{
			SourceMode: model.SourceMode(d.Request.SourceMode),
			RequestID:  d.Request.RequestID,
			Isolated:   d.Request.Isolated,
			Source: model.Source{
				Worktree:   d.Request.Worktree,
				WorkingDir: d.Request.WorkingDir,
				Commit:     d.Request.Commit,
				Branch:     d.Request.Branch,
			},
			Argv:        append([]string{}, d.Request.Argv...),
			WaitTimeout: time.Duration(d.Request.WaitTimeoutNS),
			RunTimeout:  time.Duration(d.Request.RunTimeoutNS),
		},
		Phase:             model.JobPhase(d.Phase),
		Outcome:           model.JobOutcome(d.Outcome),
		AdmittedAt:        d.AdmittedAt.UTC(),
		ClaimedAt:         utcPtr(d.ClaimedAt),
		StartedAt:         utcPtr(d.StartedAt),
		ExitedAt:          utcPtr(d.ExitedAt),
		FinishedAt:        utcPtr(d.FinishedAt),
		LastOutputAt:      utcPtr(d.LastOutputAt),
		CancelRequestedAt: utcPtr(d.CancelRequestedAt),
		ExitCode:          intPtr(d.ExitCode),
	}
	if d.Diagnostic != nil {
		diag := model.Diagnostic(*d.Diagnostic)
		j.Diagnostic = &diag
	}
	if n := len(d.AssetDiagnostics); n > 0 {
		j.AssetDiagnostics = make([]model.AssetDiagnostic, 0, n)
	}
	for _, a := range d.AssetDiagnostics {
		j.AssetDiagnostics = append(j.AssetDiagnostics, model.AssetDiagnostic{
			Path:       a.Path,
			ObjectID:   a.ObjectID,
			Diagnostic: model.Diagnostic{Code: a.Code, Message: a.Message, Hint: a.Hint},
		})
	}
	return j
}

func leaseToDoc(l *model.ActiveLease) *leaseDoc {
	if l == nil {
		return nil
	}
	d := &leaseDoc{Token: l.Token, JobID: l.JobID}
	j := l.Journal
	d.Journal = journalDoc{
		StageStarted:   j.StageStarted,
		LaunchPending:  j.LaunchPending,
		ProcessStopped: j.ProcessStopped,
	}
	if j.SavedCheckout != nil {
		d.Journal.SavedCheckout = &savedCheckoutDoc{Commit: j.SavedCheckout.Commit, BranchRef: j.SavedCheckout.BranchRef}
	}
	if j.Process != nil {
		p := processDoc(*j.Process)
		d.Journal.Process = &p
	}
	return d
}

func leaseFromDoc(d *leaseDoc) *model.ActiveLease {
	if d == nil {
		return nil
	}
	l := &model.ActiveLease{Token: d.Token, JobID: d.JobID}
	j := d.Journal
	l.Journal = model.RecoveryJournal{
		StageStarted:   j.StageStarted,
		LaunchPending:  j.LaunchPending,
		ProcessStopped: j.ProcessStopped,
	}
	if j.SavedCheckout != nil {
		l.Journal.SavedCheckout = &model.SavedCheckout{Commit: j.SavedCheckout.Commit, BranchRef: j.SavedCheckout.BranchRef}
	}
	if j.Process != nil {
		p := model.ProcessIdentity(*j.Process)
		l.Journal.Process = &p
	}
	return l
}

func blockToDoc(b *model.BuilderBlock) *blockDoc {
	if b == nil {
		return nil
	}
	return &blockDoc{
		Token: b.Token, Diagnostic: diagnosticDoc(b.Diagnostic), Active: leaseToDoc(b.Active),
		Maintenance: maintenanceToDoc(b.Maintenance), Shared: b.Shared,
	}
}

func blockFromDoc(b *blockDoc) *model.BuilderBlock {
	if b == nil {
		return nil
	}
	return &model.BuilderBlock{
		Token: b.Token, Diagnostic: model.Diagnostic(b.Diagnostic), Active: leaseFromDoc(b.Active),
		Maintenance: maintenanceFromDoc(b.Maintenance), Shared: b.Shared,
	}
}

func maintenanceToDoc(m *model.MaintenanceLease) *maintenanceDoc {
	if m == nil {
		return nil
	}
	d := &maintenanceDoc{Token: m.Token, Owner: processDoc(m.Owner)}
	if m.PoolSetupLock.Inode != 0 {
		d.PoolSetupLock = &m.PoolSetupLock
	}
	return d
}

func maintenanceFromDoc(d *maintenanceDoc) *model.MaintenanceLease {
	if d == nil {
		return nil
	}
	m := &model.MaintenanceLease{Token: d.Token, Owner: model.ProcessIdentity(d.Owner)}
	if d.PoolSetupLock != nil {
		m.PoolSetupLock = *d.PoolSetupLock
	}
	return m
}

func blockMaintenance(b *blockDoc) *maintenanceDoc {
	if b == nil {
		return nil
	}
	return b.Maintenance
}

func hasPoolSetup(m *maintenanceDoc, b *blockDoc) bool {
	for _, lease := range []*maintenanceDoc{m, blockMaintenance(b)} {
		if lease != nil && lease.PoolSetupLock != nil {
			return true
		}
	}
	return false
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func intPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
