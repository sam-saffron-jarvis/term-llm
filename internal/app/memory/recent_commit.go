package memory

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	memorydb "github.com/term-llm/term-llm/internal/memory"
)

// recentBudget validates a byte cap before any provider or store work.
func recentBudget(flag string, value, bytesPerUnit int) (int, error) {
	if value <= 0 {
		return 0, fmt.Errorf("%s must be > 0", flag)
	}
	if value > math.MaxInt32/bytesPerUnit {
		return 0, fmt.Errorf("%s is too large", flag)
	}
	if value*bytesPerUnit < minRecentBytes {
		return 0, fmt.Errorf("%s is too small: recent.md needs at least %d bytes", flag, minRecentBytes)
	}
	return value * bytesPerUnit, nil
}

// recentInput is one run's evidence and the checkpoints that consume it.
type recentInput struct {
	Evidence    string
	Sources     []recentSource
	Checkpoints []memorydb.MetaUpdate
}

// recentEditor is the only writer of recent.md. The file is authoritative; the
// database holds item clocks, fences and the record that makes a write
// recoverable.
type recentEditor struct {
	Store      *memorydb.Store
	Agent      string
	Path       string
	MaxBytes   int
	DryRun     bool
	Protection *memoryProtection
	// Collect gathers evidence. missing asks it to include enough stored facts
	// to rebuild an absent file.
	Collect func(now time.Time, missing bool) (recentInput, error)
	Propose func(prompt string) ([]json.RawMessage, error)
}

// recentState is stored per agent and canonical file. It never holds item text.
type recentState struct {
	Clocks map[string]recentClock `json:"clocks,omitempty"`
	Fences []recentFence          `json:"fences,omitempty"`
}

// recentPending records a file replacement and the metadata to commit once the
// new file is on disk.
type recentPending struct {
	Old     string                `json:"old"`
	New     string                `json:"new"`
	Updates []memorydb.MetaUpdate `json:"updates"`
}

type recentFile struct {
	Content string
	Exists  bool
	ModTime time.Time
}

func (f recentFile) identity() string {
	if !f.Exists {
		return "missing"
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(f.Content)))
}

func (e *recentEditor) metaKey(kind string) string {
	return fmt.Sprintf("recent_%s_v1_%x", kind, sha256.Sum256([]byte(e.Agent+"\x00"+e.Path)))
}

func (e *recentEditor) run(ctx context.Context) error {
	path, err := canonicalRecentPath(e.Path)
	if err != nil {
		return fmt.Errorf("resolve recent.md: %w", err)
	}
	e.Path = path
	if e.DryRun {
		return e.update(ctx)
	}
	return withLockedRecentFile(path, func() error { return e.update(ctx) })
}

func (e *recentEditor) update(ctx context.Context) error {
	disk, err := readRecentFile(e.Path)
	if err != nil {
		return err
	}
	if unrecorded, err := e.recoverPending(ctx, disk); err != nil || unrecorded {
		return err
	}
	stored, err := e.Store.GetMeta(ctx, e.metaKey("state"))
	if err != nil {
		return fmt.Errorf("read recent.md state: %w", err)
	}
	var state recentState
	if stored != "" {
		if err := json.Unmarshal([]byte(stored), &state); err != nil {
			fmt.Fprintln(os.Stderr, "warning: recent.md clocks are unreadable; using the dates in the file")
		}
	}

	now := time.Now().UTC()
	input, err := e.Collect(now, !disk.Exists)
	if err != nil {
		return err
	}
	edit := e.open(disk, state, &input, now)
	if len(input.Sources) > 0 {
		if err := edit.ask(e, input); err != nil {
			return err
		}
	}
	next, err := edit.render(e, len(input.Sources) > 0)
	if err != nil {
		return err
	}
	if e.DryRun {
		if len(input.Sources) > 0 || next != disk {
			fmt.Println(e.Protection.sanitize(strings.TrimSuffix(next.Content, "\n")))
		}
		edit.report()
		return nil
	}

	edit.ledger.pruneFences(now)
	encoded, err := json.Marshal(recentState{edit.ledger.clocks(), edit.ledger.Fences})
	if err != nil {
		return fmt.Errorf("encode recent.md state: %w", err)
	}
	updates := input.Checkpoints
	if string(encoded) != stored && (stored != "" || string(encoded) != "{}") {
		updates = append(updates, memorydb.MetaUpdate{Key: e.metaKey("state"), Value: string(encoded)})
	}
	if err := e.publish(ctx, edit, next, updates); err != nil {
		return err
	}
	edit.report()
	return nil
}

// recentRun is the file as one run found it and the items it will leave.
type recentRun struct {
	disk              recentFile
	onDisk            []recentItem
	managed           bool
	now               time.Time
	ledger            *recentLedger
	applied, rejected recentTally
}

// open dates and expires the stored items. A file in an unknown layout becomes
// one more evidence entry instead, so no line vanishes unread.
func (e *recentEditor) open(disk recentFile, state recentState, input *recentInput, now time.Time) *recentRun {
	run := &recentRun{disk: disk, now: now, applied: recentTally{}, rejected: recentTally{}}
	fileTime := disk.ModTime
	if fileTime.After(now) {
		fileTime = now
	}
	run.onDisk, run.managed = parseRecent(disk.Content)
	if !run.managed {
		evidence := recentEvidence{sources: input.Sources}
		evidence.WriteString(input.Evidence)
		evidence.add(recentSource{At: fileTime}, "Existing recent.md to convert (add every fact that still matters)", e.Protection.sanitize(disk.Content))
		input.Evidence, input.Sources = evidence.String(), evidence.sources
	}
	if !run.managed || !disk.Exists {
		state.Clocks = nil // absence here is not a deletion by hand
	}
	for i := range input.Sources {
		source := &input.Sources[i]
		if source.At.IsZero() {
			source.Unresolved = true
		}
		if source.At.IsZero() || source.At.After(now) {
			source.At = now
		}
	}
	run.ledger = openRecentLedger(run.onDisk, state.Clocks, state.Fences, fileTime, now)
	if n := run.ledger.redact(e.Protection); n > 0 {
		run.applied["redacted"] = n
	}
	run.ledger.expire(now)
	return run
}

func (r *recentRun) ask(e *recentEditor, input recentInput) error {
	edits, err := e.Propose(recentUserPrompt(r.ledger.Items, input.Evidence))
	if err != nil {
		return err
	}
	var applied recentTally
	applied, r.rejected = r.ledger.apply(edits, input.Sources, r.now, e.Protection)
	maps.Copy(r.applied, applied)
	r.ledger.fit(e.MaxBytes, r.now)
	if !r.managed && len(r.ledger.Items) == 0 {
		return fmt.Errorf("convert recent.md: the response kept no usable item (rejected: %s); the file and checkpoints are unchanged; "+
			"the file was last changed on %s, so if its facts have expired, rewrite those that still matter as \"- fact\" lines under \"### %s\" or another section, or move the file to an archive, then retry",
			r.rejected, r.disk.ModTime.UTC().Format(recentDay), recentRooms[recentRulesRoom].Name)
	}
	return nil
}

// render returns the file untouched unless an item really changed.
func (r *recentRun) render(e *recentEditor, asked bool) (recentFile, error) {
	// Dates are ours, and beside "password: [redacted]" one reads as a value.
	undated := slices.Clone(r.ledger.Items)
	for i := range undated {
		undated[i].Day = ""
	}
	if err := e.Protection.check(renderRecentBody(undated)); err != nil {
		return r.disk, fmt.Errorf("check recent.md: %w", err)
	}
	if r.managed && renderRecentBody(r.ledger.Items) == renderRecentBody(r.onDisk) &&
		(!asked || (r.disk.Exists && len(r.disk.Content) <= e.MaxBytes)) {
		return r.disk, nil
	}
	return recentFile{Content: renderRecent(r.ledger.Items, r.now), Exists: true}, nil
}

func (e *recentEditor) publish(ctx context.Context, run *recentRun, next recentFile, updates []memorydb.MetaUpdate) error {
	if err := e.verify(run.disk); err != nil {
		return err
	}
	if next == run.disk {
		return e.Store.CommitMeta(ctx, updates...)
	}
	if !run.managed {
		if err := backupRecentFile(e.Path, run.disk.Content, run.now); err != nil {
			return fmt.Errorf("back up recent.md before converting it: %w", err)
		}
	}
	return e.replace(ctx, run.disk, next, updates)
}

// replace orders three durable steps: record the intent, swap the file, then
// commit checkpoints and clear the intent together. A crash after the swap
// leaves enough to finish without asking the model again.
func (e *recentEditor) replace(ctx context.Context, disk, next recentFile, updates []memorydb.MetaUpdate) error {
	pending, err := json.Marshal(recentPending{Old: disk.identity(), New: next.identity(), Updates: updates})
	if err != nil {
		return fmt.Errorf("encode recent.md intent: %w", err)
	}
	if err := e.Store.CommitMeta(ctx, memorydb.MetaUpdate{Key: e.metaKey("pending"), Value: string(pending)}); err != nil {
		return fmt.Errorf("record recent.md intent: %w", err)
	}
	err = writeRecentFileAtomically(e.Path, next.Content, func() error { return e.verify(disk) })
	if err != nil {
		// Keep the intent if the swap landed but could not be flushed.
		if current, readErr := readRecentFile(e.Path); readErr == nil && current.identity() != next.identity() {
			_ = e.finish(ctx, nil)
		}
		return fmt.Errorf("write recent.md: %w", err)
	}
	return e.finish(ctx, updates)
}

// verify rejects a run whose starting file changed while the model answered.
func (e *recentEditor) verify(disk recentFile) error {
	current, err := readRecentFile(e.Path)
	if err == nil && current.identity() != disk.identity() {
		err = errors.New("recent.md changed while it was being updated; checkpoints are unchanged; retry the update")
	}
	return err
}

func (e *recentEditor) finish(ctx context.Context, updates []memorydb.MetaUpdate) error {
	if err := e.Store.CommitMeta(ctx, append(slices.Clone(updates), memorydb.MetaUpdate{Key: e.metaKey("pending")})...); err != nil {
		return fmt.Errorf("commit recent.md checkpoints (the next run finishes this): %w", err)
	}
	return nil
}

// recoverPending settles an interrupted replace. unrecorded is only true for a
// dry run, which may not finish the commit and would repeat consumed evidence.
func (e *recentEditor) recoverPending(ctx context.Context, disk recentFile) (unrecorded bool, err error) {
	raw, err := e.Store.GetMeta(ctx, e.metaKey("pending"))
	if err != nil {
		return false, fmt.Errorf("read recent.md intent: %w", err)
	}
	if raw == "" {
		return false, nil
	}
	var pending recentPending
	landed := json.Unmarshal([]byte(raw), &pending) == nil && pending.New == disk.identity()
	if e.DryRun {
		if landed {
			fmt.Fprintln(os.Stderr, "memory: the last recent.md update still needs its checkpoints recorded; run once without --dry-run")
		}
		return landed, nil
	}
	if landed {
		return false, e.finish(ctx, pending.Updates)
	}
	if pending.Old != disk.identity() {
		fmt.Fprintln(os.Stderr, "warning: recent.md changed after an interrupted update; continuing from the current file")
	}
	return false, e.finish(ctx, nil)
}

// report names what was lost by hash and counts the rest, never quoting memory.
func (r *recentRun) report() {
	for _, loss := range r.ledger.Lost {
		fmt.Fprintf(os.Stderr, "memory: recent.md %s\n", loss)
	}
	if len(r.applied) > 0 {
		fmt.Fprintf(os.Stderr, "memory: recent.md %s\n", r.applied)
	}
	if len(r.rejected) > 0 {
		fmt.Fprintf(os.Stderr, "memory: recent.md rejected edits: %s\n", r.rejected)
	}
}
