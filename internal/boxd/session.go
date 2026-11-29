package boxd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/shady2k/nomad-driver-lima/internal/boxd/acp"
)

// DaemonConfig is everything boxd needs to run.
type DaemonConfig struct {
	Socket     string // unix socket path (default /run/boxd/boxd.sock)
	StateDir   string // durable state: sessions and transcripts (default /var/lib/boxd)
	RuntimeDir string // executor configuration for this boot (default /run/boxd)
	// SecretsDir is where the Nomad driver puts the executor credentials. The
	// guest mounts them read-only from the host's tmpfs, never from a disk.
	SecretsDir string    // (default /run/box/secrets)
	LocalDir   string    // files the driver copies in (default /etc/box/local)
	PrimeAgent string    // prime-agent binary (default: PATH)
	OpenCode   string    // opencode binary (default: PATH)
	ClaudeACP  string    // claude-agent-acp binary (default: PATH)
	Journal    io.Writer // event feed destination (stdout in the guest)
	// AddonsDir is the image's addons directory (default <platform dir>/addons,
	// i.e. /opt/box/addons).
	AddonsDir string
	// PlatformDir is the platform bundle mounted read-only here (default
	// /opt/box): a directory with a manifest.json and the executors in its bin/.
	PlatformDir string
	// Seal is where the seal cleans and where it proves the result. Nil means
	// the guest's own layout (/work, every home, the one filesystem).
	Seal *SealPaths
	// Fstrim and Journalctl are the guest's own tools (default "fstrim" and
	// "journalctl"); a test names its own, or a guest images without fstrim.
	Fstrim     string
	Journalctl string
	// Userdel is the guest's own userdel (default "userdel"); a test names its
	// own, so a seal never deletes an account of the machine the test runs on.
	Userdel string
	// ProcRoot is where the guest's process table is read (default /proc); a
	// test points it at a tree of its own (stillrunning.go).
	ProcRoot string
	// ProgressEvery is how long a running turn may be silent in the journal
	// before it writes a progress line (default two minutes).
	ProgressEvery time.Duration
	// Diagnostics follows the guest kernel, memory and disk and the
	// executors' own log files into the journal (diag.go); boxd in a box sets
	// it, tests leave it off.
	Diagnostics  bool
	Logf         func(string, ...any)
	Now          func() time.Time
	CancelGrace  time.Duration // how long a cancel waits for the executor to agree
	StartTimeout time.Duration // initialize + session/new budget
	TurnLimit    time.Duration // hard ceiling on one turn (0 = none)
	// OutsideTurnQuiet is how long an executor that keeps sending updates with
	// no turn running must be quiet before the session stops reporting it
	// (default one minute).
	OutsideTurnQuiet time.Duration
}

func (c DaemonConfig) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

func (c DaemonConfig) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return now()
}

// primeConfigDir is the prime agent directory boxd hands the executor through
// PRIME_AGENT_CODING_AGENT_DIR: the mutable copy of its secrets, in the runtime
// directory, which is a tmpfs. It is never on the box disk.
func (c DaemonConfig) primeConfigDir() string {
	d := filepath.Join(c.RuntimeDir, "executors", "prime")
	if dirExists(d) && !isEmptyDir(d) {
		return d
	}
	return ""
}

// executorsDir is where boxd keeps the mutable copy of every executor's secrets
// and each executor's XDG_CONFIG_HOME, on the tmpfs. HOMEs are on the disk
// (executorDirs).
func (c DaemonConfig) executorsDir() string { return filepath.Join(c.RuntimeDir, "executors") }

// addonsDir is where the platform bundle keeps the operator's addons (see
// images/README.md); an addon there may declare a model catalog.
func (c DaemonConfig) addonsDir() string {
	if c.AddonsDir != "" {
		return c.AddonsDir
	}
	return filepath.Join(c.platformDir(), "addons")
}

// fstrimBin is the binary the seal trims the free space with.
func (c DaemonConfig) fstrimBin() string {
	if c.Fstrim != "" {
		return c.Fstrim
	}
	return "fstrim"
}

// procRoot is where the guest's process table is read (default /proc). A test
// gives a tree of its own, so a scan reads what the test put there and not
// whatever else the machine runs.
func (c DaemonConfig) procRoot() string {
	if c.ProcRoot != "" {
		return c.ProcRoot
	}
	return "/proc"
}

// outsideTurnQuiet is how long a session may take no update before the episode
// of updates outside a turn ends.
func (c DaemonConfig) outsideTurnQuiet() time.Duration {
	if c.OutsideTurnQuiet > 0 {
		return c.OutsideTurnQuiet
	}
	return time.Minute
}

// journalctlBin is the binary the seal rotates and vacuums the journal with.
func (c DaemonConfig) journalctlBin() string {
	if c.Journalctl != "" {
		return c.Journalctl
	}
	return "journalctl"
}

// userdelBin is the binary the seal removes the login account Lima made with.
func (c DaemonConfig) userdelBin() string {
	if c.Userdel != "" {
		return c.Userdel
	}
	return "userdel"
}

// Defaults fills in every unset field.
func (c DaemonConfig) withDefaults() DaemonConfig {
	if c.Socket == "" {
		c.Socket = "/run/boxd/boxd.sock"
	}
	if c.StateDir == "" {
		c.StateDir = "/var/lib/boxd"
	}
	if c.RuntimeDir == "" {
		c.RuntimeDir = "/run/boxd"
	}
	if c.SecretsDir == "" {
		c.SecretsDir = "/run/box/secrets"
	}
	if c.LocalDir == "" {
		c.LocalDir = "/etc/box/local"
	}
	if c.PrimeAgent == "" {
		c.PrimeAgent = "prime-agent"
	}
	if c.OpenCode == "" {
		c.OpenCode = "opencode"
	}
	if c.ClaudeACP == "" {
		c.ClaudeACP = "claude-agent-acp"
	}
	if c.CancelGrace == 0 {
		c.CancelGrace = 5 * time.Second
	}
	if c.StartTimeout == 0 {
		c.StartTimeout = 180 * time.Second
	}
	return c
}

// Manager owns every session of the box.
type Manager struct {
	cfg   DaemonConfig
	store *Store

	mu       sync.Mutex
	sessions map[string]*session
	order    []string

	// prep is the box's preparation (prepare.go); sessions wait for it.
	prep *preparer

	// stillRunningErr makes a scan of the guest's process table (stillrunning.go)
	// say its failure once, not once per turn, and leftoverErr the same for the
	// work running with no turn in progress.
	stillRunningErr sync.Once
	leftoverErr     sync.Once

	// sealed is set by a seal: the box is an image now, so the daemon keeps no
	// session and starts none. Without it, the shutdown that follows the seal
	// would write the session list back into the state directory the seal just
	// deleted.
	sealed bool

	// secrets is the digest of the executor credentials boxd last worked with
	// (see rememberSecrets); secretsMu guards it.
	secretsMu sync.Mutex
	secrets   string

	// outsideDone stops the watcher that ends the episodes of executor updates
	// outside a turn (watchOutsideTurn).
	outsideDone chan struct{}
	outsideOnce sync.Once

	// startedAt is when boxd came up: a box where no turn has run is idle since
	// then (Activity).
	startedAt time.Time
}

// Prepare is the box's preparation.
func (m *Manager) Prepare() *preparer { return m.prep }

// NewManager loads the persisted sessions and prepares the state directory.
func NewManager(cfg DaemonConfig) (*Manager, error) {
	cfg = cfg.withDefaults()
	if err := prepareExecutorDirs(cfg); err != nil {
		cfg.logf("executor secrets: %v", err)
	}
	store, err := NewStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	m := &Manager{cfg: cfg, store: store, sessions: map[string]*session{}, prep: newPreparer(cfg), startedAt: cfg.now()}
	m.secrets = secretsDigest(cfg)
	if err := m.load(); err != nil {
		return nil, err
	}
	m.outsideDone = make(chan struct{})
	go m.watchOutsideTurn(m.outsideDone)
	return m, nil
}

// rememberSecrets records the digest of the credentials boxd works with now and
// reports whether they differ from the ones it had before. A reload uses it to
// leave every executor running when nothing changed.
func (m *Manager) rememberSecrets(digest string) bool {
	m.secretsMu.Lock()
	defer m.secretsMu.Unlock()
	changed := m.secrets != digest
	m.secrets = digest
	return changed
}

func (m *Manager) load() error {
	st, err := m.store.Load()
	if err != nil {
		return err
	}
	for _, ps := range st.Sessions {
		s := &session{
			m:    m,
			meta: ps.Session,
			log: &eventLog{
				store:   m.store,
				journal: m.cfg.Journal,
				session: ps.ID,
				seq:     m.store.LastSeq(ps.ID),
				now:     m.cfg.now,
			},
		}
		for _, t := range ps.Turns {
			ts := &turnState{Turn: t, done: make(chan struct{})}
			if t.State != TurnRunning {
				close(ts.done)
			}
			s.turns = append(s.turns, ts)
		}
		// No executor survives a boxd restart: every session is resumable but idle.
		switch s.meta.State {
		case StateClosed:
			s.closed = true
		default:
			s.meta.State = StateIdle
		}
		s.meta.Pid = 0
		for _, ts := range s.turns {
			if ts.State == TurnRunning {
				ts.State = TurnError
				ts.Error = "interrupted by boxd restart"
				ended := m.cfg.now()
				ts.EndedAt = &ended
				if s.meta.ExecutorSession != "" {
					s.meta.State = StateIdle
				}
				s.log.emit(KindTurnEnd, ts.Turn.Turn, "turn interrupted by boxd restart", map[string]any{
					"state": TurnError,
				})
				close(ts.done)
			}
		}
		m.sessions[s.meta.ID] = s
		m.order = append(m.order, s.meta.ID)
	}
	if len(st.Sessions) > 0 {
		m.cfg.logf("loaded %d session(s) from %s", len(st.Sessions), m.cfg.StateDir)
	}
	return nil
}

// persist writes every session's metadata. Callers hold no lock: the snapshot is
// taken under the manager lock and each session's own lock.
func (m *Manager) persist(_ *session) {
	if m.sealed {
		// A sealed boxd has no session to keep: writing state.json back would put
		// the sessions the seal deleted into the image.
		return
	}
	m.mu.Lock()
	st := &persistedState{}
	for _, id := range m.order {
		sess := m.sessions[id]
		sess.mu.Lock()
		ps := persistedSession{Session: sess.meta}
		ps.ExecutorActive = nil
		turns := make([]Turn, 0, len(sess.turns))
		for _, t := range sess.turns {
			turns = append(turns, t.Turn)
		}
		sess.mu.Unlock()
		if len(turns) > maxPersistedTurns {
			turns = turns[len(turns)-maxPersistedTurns:]
		}
		ps.Turns = turns
		st.Sessions = append(st.Sessions, ps)
	}
	m.mu.Unlock()
	if err := m.store.Save(st); err != nil {
		m.cfg.logf("save state: %v", err)
	}
}

const maxPersistedTurns = 50

// ----------------------------------------------------------------- session ---

type session struct {
	m     *Manager
	log   *eventLog
	meta  Session // guarded by mu
	turns []*turnState

	mu     sync.Mutex
	proc   *proc
	busy   bool
	closed bool
	spawnM sync.Mutex
	cur    *turnState
	// reloadPending is set when new executor credentials arrived while a turn was
	// running; the executor is restarted when the turn ends (see finishTurn).
	reloadPending bool

	// outsideTurn is set while the executor sends updates with no turn running:
	// its turn ended in an error and boxd asked it to cancel, and it has not
	// stopped yet (see noteOutsideUpdate). lastUpdate is its last update then;
	// outsideExpected is what makes the first of them count, so an update that
	// arrives late for a turn that ended normally is not one.
	outsideTurn     bool
	outsideExpected bool
	lastUpdate      time.Time

	// toolsMu guards toolTitles: tool calls announced without their input yet,
	// by id, which are written out when the input or the result arrives.
	toolsMu    sync.Mutex
	toolTitles map[string]string
}

type turnState struct {
	Turn

	mu        sync.Mutex
	done      chan struct{}
	finishOne sync.Once
	cancelled bool
	acc       strings.Builder
	flushed   int
}

// takeTail returns the assistant text not yet reported as a message event.
func (t *turnState) takeTail() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	all := t.acc.String()
	if t.flushed >= len(all) {
		return ""
	}
	tail := strings.TrimSpace(all[t.flushed:])
	t.flushed = len(all)
	return tail
}

func (t *turnState) appendText(s string) {
	t.mu.Lock()
	t.acc.WriteString(s)
	t.mu.Unlock()
}

func (t *turnState) text() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.acc.String()
}

func (t *turnState) markCancelled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	was := t.cancelled
	t.cancelled = true
	return !was
}

func (t *turnState) isCancelled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cancelled
}

// proc is one live executor process.
type proc struct {
	name    string
	client  *acp.Client
	pid     int
	logFile *os.File
	session string // ACP session id
	rootID  string // executor transcript id ("" when the adapter keeps none)
	// watched is closed when the exit handler has recorded the exit, so a
	// shutdown can wait for the last state write.
	watched chan struct{}
}

// ------------------------------------------------------------------ events ---

type eventLog struct {
	mu      sync.Mutex
	store   *Store
	journal io.Writer
	session string
	seq     int64
	now     func() time.Time
	// last is the latest event, which the progress line of a running turn
	// names; saidAt is when the journal last heard of the session.
	last   Event
	saidAt time.Time
}

func (l *eventLog) emit(kind string, turn int, summary string, data map[string]any) {
	l.mu.Lock()
	l.seq++
	ev := Event{
		Seq:     l.seq,
		TS:      l.now(),
		Session: l.session,
		Turn:    turn,
		Kind:    kind,
		Summary: oneLine(summary, 600),
		Data:    data,
	}
	l.last = ev
	l.saidAt = ev.TS
	l.mu.Unlock()
	// The feed file is best effort: an event that cannot be appended must not
	// fail the call, and the journal line below still goes out.
	if l.store != nil {
		_ = l.store.AppendEvent(l.session, ev)
	}
	l.journalLine(turn, kindLabel(kind), ev.Summary)
}

// journalLine writes one line for a person to the journal, which is what the
// box's task log in Nomad shows: the session, the turn and what happened. The
// feed file keeps the structured event; the journal is for reading, best effort
// like the feed: a line that cannot be written is dropped.
func (l *eventLog) journalLine(turn int, what, summary string) {
	if l.journal == nil {
		return
	}
	line := fmt.Sprintf("session %s", l.session)
	if turn > 0 {
		line += fmt.Sprintf(" turn %d", turn)
	}
	// A summary that names the turn already ("turn 3 started: ...") needs no
	// label in front of it.
	switch {
	case summary == "":
		line += ": " + what
	case strings.HasPrefix(summary, "turn "):
		line += ": " + strings.TrimPrefix(summary, fmt.Sprintf("turn %d ", turn))
	default:
		line += ": " + what + ": " + summary
	}
	_, _ = io.WriteString(l.journal, line+"\n")
}

// progress writes the line that says a turn is still running, how long it has
// run and what it did last, when the session has been silent for quiet: a turn
// whose agent is busy calling tools says enough by itself.
func (l *eventLog) progress(turn int, started time.Time, quiet time.Duration) {
	l.mu.Lock()
	last := l.last
	said := l.saidAt
	l.mu.Unlock()
	now := l.now()
	if now.Sub(said) < quiet {
		return
	}
	l.mu.Lock()
	l.saidAt = now
	l.mu.Unlock()
	summary := fmt.Sprintf("running for %s", now.Sub(started).Round(time.Second))
	if last.Turn == turn && last.Kind != KindTurnStart && last.Summary != "" {
		summary += fmt.Sprintf("; last, %s ago, %s: %s", now.Sub(last.TS).Round(time.Second),
			kindLabel(last.Kind), oneLine(last.Summary, 160))
	} else {
		summary += "; waiting for the model's first answer"
	}
	l.journalLine(turn, "still working", summary)
}

// kindLabel is an event kind in the words of a journal line.
func kindLabel(kind string) string {
	switch kind {
	case KindTurnStart:
		return "started"
	case KindMessage:
		return "the agent says"
	case KindTool:
		return "tool"
	case KindToolResult:
		return "tool finished"
	case KindTurnEnd:
		return "finished"
	case KindExecutorExit:
		return "executor exited"
	case KindExecutorRestart:
		return "executor restarted"
	default:
		return kind
	}
}

// oneLine collapses whitespace and truncates, so an event summary can never
// carry a prompt or a tool body in full.
func oneLine(s string, max int) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	s = strings.TrimSpace(s)
	if max > 0 && len(s) > max {
		cut := max
		for cut > 0 && !utf8Start(s[cut]) {
			cut--
		}
		s = s[:cut] + "..."
	}
	return s
}

// utf8Start reports whether b starts a UTF-8 sequence, so truncation never
// splits a rune.
func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// -------------------------------------------------------------------- API ----

// NewSession records a session. The executor process starts on the first send,
// so an idle session costs nothing.
func (m *Manager) NewSession(executor, model, cwd, title string) (Session, error) {
	// The driver copies the task files (and with them /run/box/secrets) after
	// boxd has started, so the executor directories are checked again here: a
	// session is the first moment boxd can see them.
	if err := prepareExecutorDirs(m.cfg); err != nil {
		m.cfg.logf("executor secrets: %v", err)
	}
	if m.sealed {
		return Session{}, Errorf(CodeClosed, "this box was sealed into an image: it starts no session any more. "+
			"Start a new box from the image, or from the box's own image before it was baked")
	}
	if _, err := buildExecutor(executor, m.cfg); err != nil {
		return Session{}, err
	}
	if model == "" {
		return Session{}, Errorf(CodeInvalid, "a model is required (--model <provider>/<model>)")
	}
	// A session works in the prepared sources: it does not start before they
	// are there, nor on a preparation that failed.
	if err := m.prep.sessionGate(); err != nil {
		return Session{}, err
	}
	// The list is what the provider offers to this box's key (discoverModels),
	// so a model outside it would only fail the first turn.
	if models, ok := ExecutorModels(m.cfg, executor); ok && !containsString(models, model) {
		return Session{}, Errorf(CodeInvalid, "model %s is not offered to this box's %s key; the models are: %s",
			model, executor, strings.Join(models, ", "))
	}
	if cwd == "" {
		cwd = m.cfg.sessionWorkdir(m.prep.State())
	}
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		return Session{}, Errorf(CodeInvalid, "cwd %q: %v", cwd, err)
	}
	id, err := newSessionID()
	if err != nil {
		return Session{}, err
	}
	now := m.cfg.now()
	s := &session{
		m:   m,
		log: &eventLog{store: m.store, journal: m.cfg.Journal, session: id, now: m.cfg.now},
		meta: Session{
			ID:        id,
			Executor:  executor,
			Model:     model,
			Cwd:       cwd,
			Title:     title,
			State:     StateIdle,
			CreatedAt: now,
		},
	}
	if err := os.MkdirAll(m.store.PrimeDir(id), 0o700); err != nil {
		return Session{}, err
	}
	m.mu.Lock()
	m.sessions[id] = s
	m.order = append(m.order, id)
	m.mu.Unlock()
	m.persist(s)
	return s.meta, nil
}

func newSessionID() (string, error) {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "s-" + hex.EncodeToString(b[:]), nil
}

// List returns every session in creation order.
func (m *Manager) List() []Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Session, 0, len(m.order))
	for _, id := range m.order {
		s := m.sessions[id]
		s.mu.Lock()
		out = append(out, s.snapshotLocked())
		s.mu.Unlock()
	}
	return out
}

// snapshotLocked is the session as a caller reads it: the stored record, plus
// how long ago its executor last sent an update outside a turn, when it is
// doing that. The caller holds s.mu.
func (s *session) snapshotLocked() Session {
	out := s.meta
	out.ExecutorActive = nil
	if s.outsideTurn {
		seconds := int(s.m.cfg.now().Sub(s.lastUpdate).Round(time.Second) / time.Second)
		if seconds < 0 {
			seconds = 0
		}
		out.ExecutorActive = &seconds
	}
	return out
}

// Reload re-reads the executor credentials and refreshes the runtime directory.
//
// This is how a running box gets new executor credentials without being
// recreated: the operator updates the Nomad Variable, Nomad re-renders the
// task's secrets, the box driver puts them where the guest mounts them and
// calls this. Idle executors are stopped so the next turn starts with the new
// configuration; a session with a turn running is left alone and its executor
// restarts after the turn, so a reload never kills work in flight.
//
// A reload that brings the same content restarts nothing. The comparison is of
// the credential files' bytes, not their modification time and not whether they
// were written again: Nomad re-renders a template whose Variable was written and
// put back, and a box that restarted its executors for that would kill the turns
// it was asked to keep.
func (m *Manager) Reload() (ReloadResult, error) {
	before := secretsDigest(m.cfg)
	if err := prepareExecutorDirs(m.cfg); err != nil {
		return ReloadResult{}, Errorf(CodeInternal, "reload the executor credentials: %v", err)
	}
	res := ReloadResult{Configured: []string{}}
	if m.rememberSecrets(before) {
		for _, s := range m.List() {
			if s.State == StateClosed {
				continue
			}
			prep := m.lookupSession(s.ID)
			if prep == nil {
				continue
			}
			stopped, pending := prep.reloadExecutor()
			if stopped {
				res.Restarted = append(res.Restarted, s.ID)
			}
			if pending {
				res.Deferred = append(res.Deferred, s.ID)
			}
		}
	}
	for _, name := range executorNames {
		ex, err := buildExecutor(name, m.cfg)
		if err != nil {
			continue
		}
		if ex.Configured() {
			res.Configured = append(res.Configured, name)
		}
	}
	return res, nil
}

// ReloadResult reports what a reload did.
type ReloadResult struct {
	// Configured lists the executors that have credentials now.
	Configured []string `json:"configured"`
	// Restarted lists the sessions whose idle executor was stopped, so the next
	// turn starts it with the new configuration.
	Restarted []string `json:"restarted"`
	// Deferred lists the sessions that are running a turn: their executor
	// restarts after the turn.
	Deferred []string `json:"deferred"`
}

// lookupSession returns a session by id, or nil.
func (m *Manager) lookupSession(id string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

// Count is the number of sessions on this box, including closed ones (so the
// number matches "session ls").
func (m *Manager) Count() int { return len(m.List()) }

// TurnInProgress reports whether any session of this box is running a turn. It
// is what decides whether boxd can tell the work left in the guest apart from
// the work a turn is doing (stillrunning.go).
func (m *Manager) TurnInProgress() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.order {
		s := m.sessions[id]
		s.mu.Lock()
		busy := s.busy
		s.mu.Unlock()
		if busy {
			return true
		}
	}
	return false
}

// Activity reports whether a turn runs now and how long since the last one
// ended, over every session of the box.
//
// A box where no turn has run since boxd started is idle since then: a box that
// has just booted is idle, and that is what a host asking about it wants to
// know. Nothing here stops anything.
func (m *Manager) Activity() Activity {
	now := m.cfg.now()
	m.mu.Lock()
	sessions := make([]*session, 0, len(m.order))
	for _, id := range m.order {
		sessions = append(sessions, m.sessions[id])
	}
	m.mu.Unlock()
	busy := false
	last := m.startedAt
	for _, s := range sessions {
		s.mu.Lock()
		if s.busy {
			busy = true
		}
		for _, ts := range s.turns {
			if ts.EndedAt != nil && ts.EndedAt.After(last) {
				last = *ts.EndedAt
			}
		}
		s.mu.Unlock()
	}
	idle := int64(now.Sub(last) / time.Second)
	if idle < 0 {
		idle = 0
	}
	return Activity{Busy: busy, IdleSeconds: idle}
}

func (m *Manager) lookup(id string) (*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, Errorf(CodeNotFound, "no session %q", id)
	}
	return s, nil
}

// Get returns one session.
func (m *Manager) Get(id string) (Session, error) {
	s, err := m.lookup(id)
	if err != nil {
		return Session{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked(), nil
}

// Send starts one turn and returns immediately.
func (m *Manager) Send(id, text string) (Turn, error) {
	s, err := m.lookup(id)
	if err != nil {
		return Turn{}, err
	}
	if strings.TrimSpace(text) == "" {
		return Turn{}, Errorf(CodeInvalid, "empty prompt")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Turn{}, Errorf(CodeClosed, "session %s is closed", id)
	}
	if s.busy {
		s.mu.Unlock()
		return Turn{}, Errorf(CodeBusy, "session %s already has a turn running", id)
	}
	n := s.meta.LastTurn + 1
	ts := &turnState{Turn: Turn{Session: id, Turn: n, State: TurnRunning, StartedAt: m.cfg.now()}, done: make(chan struct{})}
	s.turns = append(s.turns, ts)
	s.cur = ts
	s.busy = true
	// A new turn is the turn now: what the executor was doing outside the last
	// one is part of this turn's work.
	s.outsideTurn = false
	s.outsideExpected = false
	s.meta.LastTurn = n
	s.meta.State = StateRunning
	turn := ts.Turn
	s.mu.Unlock()

	m.persist(s)
	go s.runTurn(ts, text)
	return turn, nil
}

// runTurn is the body of one turn.
func (s *session) runTurn(ts *turnState, prompt string) {
	m := s.m
	s.log.emit(KindTurnStart, ts.Turn.Turn, fmt.Sprintf("turn %d started: %s", ts.Turn.Turn, oneLine(prompt, 80)), map[string]any{
		"prompt_chars": len(prompt),
	})
	p, resumed, err := s.ensureExecutor()
	if err != nil {
		if ts.isCancelled() {
			s.finishTurn(ts, TurnCancelled, "cancelled", "", "cancelled before the executor started")
			return
		}
		s.finishTurn(ts, TurnError, "", "", "executor: "+err.Error())
		return
	}
	if resumed {
		s.log.emit(KindExecutorRestart, ts.Turn.Turn, "resumed executor session "+p.rootID, map[string]any{
			"executor_session": p.rootID,
			"pid":              p.pid,
		})
	}
	if ts.isCancelled() {
		_ = p.client.Cancel(p.session)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.reportProgress(ctx, ts.Turn.Turn)
	if m.cfg.TurnLimit > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, m.cfg.TurnLimit)
		defer stop()
	}
	res, err := p.client.Prompt(ctx, p.session, prompt)

	text := ts.text()
	if err != nil {
		if ts.isCancelled() {
			s.finishTurn(ts, TurnCancelled, "cancelled", text, "cancelled")
			return
		}
		// The executor answered the turn with an error and is alive: it may
		// still be working -- a tool it started before it failed -- and a turn
		// that ended is not a turn the agent may keep writing in with something
		// else. Ask it to stop, and watch for what it still sends (see
		// noteOutsideUpdate): events outside a turn are what a second writer in
		// the same working copy looked like.
		var rpc *acp.RPCError
		if errors.As(err, &rpc) && s.executorAlive(p) {
			s.expectUpdatesOutsideTurn()
			_ = p.client.Cancel(p.session)
		}
		s.finishTurn(ts, TurnError, "", text, promptErrorSentence(err, p))
		return
	}
	stop := res.StopReason
	state := TurnDone
	switch {
	case stop == "cancelled" || ts.isCancelled():
		state = TurnCancelled
	}
	s.finishTurn(ts, state, stop, text, "")
}

// reportProgress writes a progress line whenever the session has been silent
// for ProgressEvery, until ctx ends, so the task log says a long turn is alive
// and what it last did.
func (s *session) reportProgress(ctx context.Context, turn int) {
	every := s.m.cfg.ProgressEvery
	if every <= 0 {
		every = 2 * time.Minute
	}
	started := s.m.cfg.now()
	ticker := time.NewTicker(every / 4)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.log.progress(turn, started, every)
		}
	}
}

func promptErrorSentence(err error, p *proc) string {
	var rpc *acp.RPCError
	if errors.As(err, &rpc) {
		return fmt.Sprintf("executor error: %s", oneLine(rpc.Error(), 200))
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "turn timed out"
	}
	return fmt.Sprintf("executor stopped: %s (pid %d)", oneLine(err.Error(), 160), p.pid)
}

// executorAlive reports whether p is the session's live executor process.
func (s *session) executorAlive(p *proc) bool {
	if p == nil {
		return false
	}
	s.mu.Lock()
	current := s.proc
	s.mu.Unlock()
	if current != p {
		return false
	}
	select {
	case <-p.client.Done():
		return false
	default:
		return true
	}
}

// expectUpdatesOutsideTurn records that the turn ended in an error while the
// executor is alive, so the next update it sends with no turn running is the
// executor still working after its turn.
func (s *session) expectUpdatesOutsideTurn() {
	s.mu.Lock()
	s.outsideExpected = true
	s.outsideTurn = false
	s.mu.Unlock()
}

// noteOutsideUpdate records one update that arrived with no turn running, while
// the session expects them. It is the measurement `executor_active` reports, and
// it says so once in the journal rather than once per update.
func (s *session) noteOutsideUpdate() {
	s.mu.Lock()
	if !s.outsideExpected || s.busy {
		s.mu.Unlock()
		return
	}
	first := !s.outsideTurn
	s.outsideTurn = true
	s.lastUpdate = s.m.cfg.now()
	s.mu.Unlock()
	if first {
		s.log.journalLine(0, "active outside a turn",
			"the turn ended in an error but the executor keeps working: it was asked to cancel, and what it still sends is recorded until it stops")
	}
}

// noteOutsideQuiet ends an episode of updates outside a turn once the executor
// has been quiet for quiet. It returns whether it ended one.
func (s *session) noteOutsideQuiet(quiet time.Duration) bool {
	s.mu.Lock()
	if !s.outsideTurn || s.m.cfg.now().Sub(s.lastUpdate) < quiet {
		s.mu.Unlock()
		return false
	}
	s.outsideTurn = false
	s.outsideExpected = false
	s.mu.Unlock()
	s.log.journalLine(0, "active outside a turn",
		fmt.Sprintf("the executor has sent nothing for %s; it is quiet again", quiet.Round(time.Second)))
	return true
}

// watchOutsideTurn ends the episodes of updates outside a turn, so a session
// that stopped says so in the journal and stops reporting executor_active.
func (m *Manager) watchOutsideTurn(done <-chan struct{}) {
	quiet := m.cfg.outsideTurnQuiet()
	every := quiet / 10
	if every < 10*time.Millisecond {
		every = 10 * time.Millisecond
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			for _, meta := range m.List() {
				s, err := m.lookup(meta.ID)
				if err != nil {
					continue
				}
				s.noteOutsideQuiet(quiet)
			}
		}
	}
}

// finishTurn closes a turn exactly once and publishes its result.
func (s *session) finishTurn(ts *turnState, state, stopReason, text, errMsg string) {
	ts.finishOne.Do(func() {
		text = strings.TrimSpace(text)
		if tail := ts.takeTail(); tail != "" {
			s.log.emit(KindMessage, ts.Turn.Turn, oneLine(tail, 240), map[string]any{
				"chars": len(tail),
			})
		}
		if state == TurnError && errMsg != "" {
			s.log.emit(KindError, ts.Turn.Turn, errMsg, nil)
		}
		if state == TurnCancelled && ts.isCancelled() {
			stopReason = "cancelled"
		}
		ended := s.m.cfg.now()
		// What the turn left running is measured at the moment it ended, and
		// outside every lock: a scan that fails says nothing and never fails the
		// turn (stillrunning.go).
		s.mu.Lock()
		meta := s.meta
		pid := 0
		if s.proc != nil {
			pid = s.proc.pid
		}
		s.mu.Unlock()
		still := s.m.stillRunningAt(ts.StartedAt, ended, meta.ID, pid)
		s.mu.Lock()
		ts.State = state
		ts.StopReason = stopReason
		ts.Text = text
		ts.Error = errMsg
		ts.EndedAt = &ended
		ts.StillRunning = still
		s.busy = false
		if s.cur == ts {
			s.cur = nil
		}
		if !s.closed {
			if s.proc != nil {
				s.meta.State = StateIdle
			} else {
				s.meta.State = StateDead
			}
		}
		cur := ts.Turn
		s.mu.Unlock()

		summary := fmt.Sprintf("turn %d %s", cur.Turn, state)
		took := ""
		if !cur.StartedAt.IsZero() && cur.EndedAt != nil {
			took = " after " + cur.EndedAt.Sub(cur.StartedAt).Round(time.Second).String()
		}
		switch {
		case state == TurnDone && strings.TrimSpace(text) != "":
			summary = oneLine(text, 160)
		case state == TurnDone:
			reason := stopReason
			if reason == "" {
				reason = "no stop reason"
			}
			summary = fmt.Sprintf("turn %d done%s (%s) without a final message", cur.Turn, took, reason)
		case state == TurnError && errMsg != "":
			summary = fmt.Sprintf("turn %d error: %s", cur.Turn, oneLine(errMsg, 160))
		case state == TurnCancelled:
			summary = fmt.Sprintf("turn %d cancelled", cur.Turn)
		}
		if took != "" && !strings.HasPrefix(summary, "turn ") {
			summary = strings.TrimPrefix(took, " ") + ": " + summary
		}
		s.log.emit(KindTurnEnd, cur.Turn, summary, map[string]any{
			"state":       state,
			"stop_reason": stopReason,
		})
		// One line after the turn's own: what it left running in the guest. The
		// turn stays what the executor said it is; this says what was seen, so
		// a person reads "a done turn" and "a build still running" together.
		if still != nil {
			s.log.journalLine(cur.Turn, fmt.Sprintf("finished, and %d process(es) it started are still running", still.Count()),
				strings.Join(still.Lines(), "; "))
		}
		s.m.persist(s)
		close(ts.done)
	})
	// A reload that arrived while this turn was running restarts the executor
	// now, so the next turn uses the new credentials.
	if s.takeReloadPending() {
		s.stopIdleExecutor("reload")
	}
}

// Wait blocks until the requested turn (0 = the latest) finishes or the timeout
// expires. A timed-out wait returns the running turn, not an error.
func (m *Manager) Wait(id string, turn int, timeout time.Duration) (Turn, error) {
	s, err := m.lookup(id)
	if err != nil {
		return Turn{}, err
	}
	s.mu.Lock()
	ts := s.findTurnLocked(turn)
	var done chan struct{}
	if ts != nil {
		done = ts.done
	}
	s.mu.Unlock()
	if ts == nil {
		return Turn{}, Errorf(CodeNotFound, "session %s has no turn %d yet", id, turn)
	}
	if timeout <= 0 {
		<-done
	} else {
		select {
		case <-done:
		case <-time.After(timeout):
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return ts.Turn, nil
}

func (s *session) findTurnLocked(turn int) *turnState {
	if len(s.turns) == 0 {
		return nil
	}
	if turn <= 0 {
		return s.turns[len(s.turns)-1]
	}
	for _, ts := range s.turns {
		if ts.Turn.Turn == turn {
			return ts
		}
	}
	return nil
}

// Events returns the session's event feed from a cursor.
func (m *Manager) Events(id string, since int64, limit int) ([]Event, int64, error) {
	events, next, _, err := m.EventsPage(id, since, limit)
	return events, next, err
}

// EventsPage is Events with the number of events there are after the cursor, so
// a caller can say that it was given a page of them and not the whole feed.
func (m *Manager) EventsPage(id string, since int64, limit int) ([]Event, int64, int, error) {
	if _, err := m.lookup(id); err != nil {
		return nil, since, 0, err
	}
	return m.store.ReadEvents(id, since, limit)
}

// Cancel asks the executor to stop the running turn; when the executor ignores
// the request the process is killed, which loses only the in-flight turn (the
// transcript is on disk).
func (m *Manager) Cancel(id string) (Turn, error) {
	s, err := m.lookup(id)
	if err != nil {
		return Turn{}, err
	}
	s.mu.Lock()
	ts := s.cur
	if ts == nil || !s.busy {
		last := (*turnState)(nil)
		if len(s.turns) > 0 {
			last = s.turns[len(s.turns)-1]
		}
		s.mu.Unlock()
		if last == nil {
			return Turn{}, Errorf(CodeNotFound, "session %s has no turns", id)
		}
		turn := last.Turn
		turn.Session = id
		return turn, nil
	}
	p := s.proc
	acpSession := ""
	if p != nil {
		acpSession = p.session
	}
	s.mu.Unlock()

	ts.markCancelled()
	if p != nil {
		_ = p.client.Cancel(acpSession)
	}
	grace := m.cfg.CancelGrace
	select {
	case <-ts.done:
	case <-time.After(grace):
		s.mu.Lock()
		p := s.proc
		s.mu.Unlock()
		s.log.emit(KindError, ts.Turn.Turn, "executor did not acknowledge the cancel; killing the process", map[string]any{
			"grace_seconds": int(grace.Seconds()),
		})
		if p != nil {
			p.client.Kill()
		}
		select {
		case <-ts.done:
		case <-time.After(10 * time.Second):
			s.finishTurn(ts, TurnCancelled, "cancelled", ts.text(), "cancelled after the executor ignored cancel")
		}
	}
	s.mu.Lock()
	t := ts.Turn
	s.mu.Unlock()
	return t, nil
}

// Close stops the executor and keeps the history.
func (m *Manager) Close(id string) error {
	s, err := m.lookup(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.meta.State = StateClosed
	s.meta.Pid = 0
	p := s.proc
	s.proc = nil
	ts := s.cur
	s.mu.Unlock()
	if ts != nil {
		// Closing mid-turn reports "cancelled", not "the executor died".
		ts.markCancelled()
	}

	if p != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = p.client.CloseSession(ctx, p.session)
		cancel()
		p.stop(5 * time.Second)
	}
	if ts != nil {
		s.finishTurn(ts, TurnCancelled, "cancelled", ts.text(), "session closed")
	}
	m.persist(s)
	s.log.emit(KindTurnEnd, s.meta.LastTurn, "session closed", nil)
	return nil
}

// Shutdown stops every executor (boxd is going down; state stays resumable).
func (m *Manager) Shutdown() {
	if m.outsideDone != nil {
		m.outsideOnce.Do(func() { close(m.outsideDone) })
	}
	sessions := m.List()
	for _, meta := range sessions {
		s, err := m.lookup(meta.ID)
		if err != nil {
			continue
		}
		s.mu.Lock()
		p := s.proc
		s.proc = nil
		s.meta.Pid = 0
		ts := s.cur
		if !s.closed {
			s.meta.State = StateIdle
		}
		s.mu.Unlock()
		if ts != nil {
			s.finishTurn(ts, TurnError, "", ts.text(), "boxd stopped")
		}
		if p != nil {
			p.stop(2 * time.Second)
		}
		m.persist(s)
	}
}

// reloadExecutor stops an idle executor so the next turn starts it with the
// configuration now in the runtime directory. A session with a turn running keeps
// its executor until the turn ends.
func (s *session) reloadExecutor() (stopped, deferred bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false, false
	}
	if s.busy {
		s.reloadPending = true
		turn := 0
		if s.cur != nil {
			turn = s.cur.Turn.Turn
		}
		s.mu.Unlock()
		// A turn is running: it ends with the executor it started with, and the
		// new credentials are what the next turn gets. The journal says so, so a
		// person reading it knows why the executor restarts afterwards.
		s.log.journalLine(turn, "reload", "the executor keeps this turn's credentials and restarts with the new ones when the turn ends")
		return false, true
	}
	p := s.proc
	s.proc = nil
	s.meta.Pid = 0
	s.meta.State = StateIdle
	s.mu.Unlock()
	if p == nil {
		return false, false
	}
	p.stop(5 * time.Second)
	s.log.journalLine(0, "reload", "new executor credentials: the idle executor was stopped and starts with them on the next turn")
	s.m.persist(s)
	return true, false
}

// takeReloadPending consumes the flag finishTurn set while a turn ran.
func (s *session) takeReloadPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := s.reloadPending
	s.reloadPending = false
	return pending
}

// stopIdleExecutor stops the executor when no turn is running. It is what a
// reload does once the running turn is over.
func (s *session) stopIdleExecutor(reason string) {
	s.mu.Lock()
	if s.busy || s.closed {
		s.reloadPending = true
		s.mu.Unlock()
		return
	}
	p := s.proc
	s.proc = nil
	s.meta.Pid = 0
	if s.meta.State != StateClosed {
		s.meta.State = StateDead
	}
	s.mu.Unlock()
	if p != nil {
		p.stop(5 * time.Second)
		s.log.emit(KindExecutorExit, s.meta.LastTurn, "executor stopped: "+reason, map[string]any{"reason": reason})
	}
	s.m.persist(s)
}

// ------------------------------------------------------------- executor ------

// ensureExecutor makes sure the session has a live executor process with an
// open ACP session. It resumes from the stored transcript instead of starting a
// fresh session when history exists.
func (s *session) ensureExecutor() (*proc, bool, error) {
	s.spawnM.Lock()
	defer s.spawnM.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false, Errorf(CodeClosed, "session closed")
	}
	if p := s.proc; p != nil {
		select {
		case <-p.client.Done():
			// dead, fall through and respawn
		default:
			s.mu.Unlock()
			return p, false, nil
		}
	}
	s.meta.State = StateStarting
	meta := s.meta
	s.mu.Unlock()
	s.m.persist(s)

	if err := os.MkdirAll(s.m.store.PrimeDir(meta.ID), 0o700); err != nil {
		return nil, false, err
	}
	adapter, err := buildExecutor(meta.Executor, s.m.cfg)
	if err != nil {
		return nil, false, err
	}
	spec := ExecSpec{
		SessionID:    meta.ID,
		Model:        meta.Model,
		Cwd:          meta.Cwd,
		SessionDir:   s.m.store.PrimeDir(meta.ID),
		ResumeRootID: meta.ExecutorSession,
	}
	before := adapter.TranscriptIDs(spec.SessionDir)
	argv, env, err := adapter.Argv(spec)
	if err != nil {
		return nil, false, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = withSessionMarker(env, meta.ID)
	cmd.Dir = spec.Cwd
	// Own process group: killing a session kills the agent and its children,
	// and nothing else.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	logFile, err := openExecutorLog(s.m.store.ExecutorLog(meta.ID))
	if err != nil {
		return nil, false, err
	}
	// The executor's stderr is its log file, and its lines are in the
	// journal too: what it does outside a turn (installing its Python,
	// downloading packages, failing to start) is no event of the session.
	cmd.Stderr = io.MultiWriter(logFile,
		newStderrLines(s.m.cfg.logf, "session "+meta.ID+" "+meta.Executor, s.m.store.ExecutorLog(meta.ID)))
	client, err := acp.NewClient(cmd)
	if err != nil {
		logFile.Close()
		return nil, false, err
	}
	if err := client.Start(); err != nil {
		logFile.Close()
		return nil, false, Errorf(CodeExecutor, "start %s: %v", meta.Executor, err)
	}
	relaxOOM(client.Pid())
	s.m.cfg.logf("session %s: started %s pid %d", meta.ID, argv[0], client.Pid())

	startCtx, cancel := context.WithTimeout(context.Background(), s.m.cfg.StartTimeout)
	defer cancel()
	resumed := meta.ExecutorSession != ""
	if _, err := client.Initialize(startCtx, "boxd/1"); err != nil {
		client.Kill()
		client.Shutdown(2 * time.Second)
		logFile.Close()
		return nil, false, Errorf(CodeExecutor, "initialize %s: %v", meta.Executor, oneLine(err.Error(), 200))
	}
	ns, err := client.NewSession(startCtx, spec.Cwd)
	if err != nil {
		client.Kill()
		client.Shutdown(2 * time.Second)
		logFile.Close()
		return nil, false, Errorf(CodeExecutor, "session/new: %v", oneLine(err.Error(), 200))
	}

	p := &proc{name: meta.Executor, client: client, pid: client.Pid(), logFile: logFile, session: ns.SessionID, rootID: meta.ExecutorSession, watched: make(chan struct{})}
	if p.rootID == "" {
		p.rootID = discoverRootID(adapter, spec.SessionDir, before)
	}

	// Adapters other than prime pick the model through their config option; the
	// prime adapter gets it on the command line.
	if meta.Executor != "prime" && meta.Model != "" {
		var opts []configOption
		for _, o := range ns.ConfigOptions {
			opts = append(opts, configOption{ID: o.ID, Name: o.Name, CurrentValue: o.CurrentValue})
		}
		// A claude turn must run the model it was asked for: the adapter would
		// otherwise answer on its own default as if it were that one, so a model
		// that cannot be selected ends the turn here, before the prompt is sent.
		// The other adapters keep their configuration in charge, and the journal
		// records what happened.
		strict := meta.Executor == "claude"
		fail := func(msg string) error {
			if !strict {
				s.log.emit(KindError, 0, msg, nil)
				return nil
			}
			client.Kill()
			client.Shutdown(2 * time.Second)
			logFile.Close()
			return Errorf(CodeExecutor, "%s", msg)
		}
		if id, value, ok := modelOption(opts, meta.Model); !ok {
			msg := fmt.Sprintf("%s offers no model option, so the session runs its own default instead of %s", meta.Executor, meta.Model)
			if strict {
				msg = fmt.Sprintf("%s offers no model option, so the turn cannot run on %s", meta.Executor, meta.Model)
			}
			if err := fail(msg); err != nil {
				return nil, false, err
			}
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			raw, err := client.Call(ctx, "session/set_config_option", map[string]any{
				"sessionId": ns.SessionID, "configId": id, "value": value,
			})
			cancel()
			selected := ""
			if err == nil {
				selected = configValueOf(raw, id)
			}
			var msg string
			switch {
			case err != nil:
				msg = fmt.Sprintf("could not select model %s through the adapter: %s", meta.Model, oneLine(err.Error(), 120))
			case selected == "" && strict:
				msg = fmt.Sprintf("%s did not confirm a model for %s", meta.Executor, meta.Model)
			case selected != "":
				// The adapter resolves what it was asked for ("claude-sonnet-5-5",
				// "shady2k-gateway/claude-sonnet-5-5") to the model it lists, so the
				// journal says which one the turn really runs.
				s.m.cfg.logf("session %s: model %s (asked for %s)", meta.ID, selected, meta.Model)
			}
			if msg != "" {
				if err := fail(msg); err != nil {
					return nil, false, err
				}
			}
		}
	}

	client.OnUpdate(s.handleUpdate)
	client.OnRequest(s.handleAgentRequest)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		client.Kill()
		client.Shutdown(2 * time.Second)
		logFile.Close()
		return nil, false, Errorf(CodeClosed, "session closed while starting")
	}
	s.proc = p
	s.meta.Pid = p.pid
	s.meta.ExecutorSession = p.rootID
	// "starting" lasts only as long as the start: a turn that asked for the
	// executor is running now, and a session without one waits.
	if s.busy {
		s.meta.State = StateRunning
	} else {
		s.meta.State = StateIdle
	}
	s.mu.Unlock()
	s.m.persist(s)
	go s.watchExit(p)
	return p, resumed && p.rootID != "", nil
}

// watchExit records an executor exit exactly once.
func (s *session) watchExit(p *proc) {
	defer close(p.watched)
	<-p.client.Done()
	<-p.client.Reaped()
	code := p.client.ExitCode()

	s.mu.Lock()
	current := s.proc
	if current == p {
		s.proc = nil
		s.meta.Pid = 0
		if !s.closed {
			s.meta.State = StateDead
		}
	}
	s.mu.Unlock()
	p.closeLog()

	turn := 0
	if cur := s.curTurn(); cur != nil {
		turn = cur.Turn.Turn
	}
	exitLine := fmt.Sprintf("%s executor exited with code %d", p.name, code)
	if code != 0 {
		if tail := lastLines(s.m.store.ExecutorLog(s.meta.ID), 5); len(tail) > 0 {
			exitLine += "; its last lines: " + strings.Join(tail, " | ")
		}
	}
	s.log.emit(KindExecutorExit, turn, exitLine, map[string]any{
		"pid":       p.pid,
		"exit_code": code,
	})
	s.m.persist(s)
}

func (s *session) curTurn() *turnState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

// updateParams is one ACP session/update notification.
type updateParams struct {
	SessionID string `json:"sessionId"`
	Update    struct {
		SessionUpdate string          `json:"sessionUpdate"`
		ToolCallID    string          `json:"toolCallId"`
		Title         string          `json:"title"`
		Kind          string          `json:"kind"`
		Status        string          `json:"status"`
		Content       json.RawMessage `json:"content"`
		RawInput      json.RawMessage `json:"rawInput"`
		RawOutput     json.RawMessage `json:"rawOutput"`
	} `json:"update"`
}

// allContentText is the text of every block of ACP content, in order.
func allContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var many []json.RawMessage
	if json.Unmarshal(raw, &many) != nil {
		return contentText(raw)
	}
	var parts []string
	for _, b := range many {
		if t := contentText(b); strings.TrimSpace(t) != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// resultLine is the journal summary of a tool's result: the exit code and the
// time when the tool reports them, then its output -- the beginning and, of a
// long one, the end, where errors and test totals are.
func resultLine(content, rawOutput json.RawMessage) string {
	text := allContentText(content)
	var prefix []string
	var out map[string]any
	if json.Unmarshal(rawOutput, &out) == nil {
		for _, k := range []string{"exit_code", "exitCode", "returncode", "code"} {
			if v, ok := out[k].(float64); ok {
				prefix = append(prefix, fmt.Sprintf("exit %d", int(v)))
				break
			}
		}
		for _, k := range []string{"elapsed", "duration", "elapsed_s", "seconds"} {
			if v, ok := out[k].(float64); ok {
				prefix = append(prefix, fmt.Sprintf("%.1fs", v))
				break
			}
		}
		if text == "" {
			var parts []string
			for _, k := range []string{"output", "stdout", "stderr", "result"} {
				if v, ok := out[k].(string); ok && strings.TrimSpace(v) != "" {
					parts = append(parts, v)
				}
			}
			text = strings.Join(parts, "\n")
		}
	} else if text == "" && len(rawOutput) > 0 {
		_ = json.Unmarshal(rawOutput, &text)
	}
	line := oneLine(text, 0)
	const head, tail = 120, 280
	if len(line) > head+tail+5 {
		h, t := head, len(line)-tail
		for h > 0 && !utf8Start(line[h]) {
			h--
		}
		for t < len(line) && !utf8Start(line[t]) {
			t++
		}
		line = line[:h] + " … " + line[t:]
	}
	if len(prefix) > 0 {
		if line == "" {
			return strings.Join(prefix, ", ")
		}
		return strings.Join(prefix, ", ") + ": " + line
	}
	return line
}

// toolInput is what a tool call does, in one line: the code of a Python cell,
// the command of a shell, the path or the query of the others. Comment-only
// and empty lines are left out, so the line starts with what runs.
func toolInput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		for _, key := range []string{"code", "command", "cmd", "script", "file_path", "path", "pattern", "url", "query", "prompt"} {
			if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
				text = v
				break
			}
			if v, ok := obj[key].([]any); ok && len(v) > 0 {
				parts := make([]string, 0, len(v))
				for _, p := range v {
					parts = append(parts, fmt.Sprint(p))
				}
				text = strings.Join(parts, " ")
				break
			}
		}
		if text == "" {
			for _, k := range sortedKeys(obj) {
				if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
					text = v
					break
				}
			}
		}
	} else {
		_ = json.Unmarshal(raw, &text)
	}
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//") {
			continue
		}
		lines = append(lines, t)
	}
	return oneLine(strings.Join(lines, " ⏎ "), 240)
}

// toolLine is the journal summary of a tool call.
func toolLine(title, input string) string {
	if title == "" {
		title = "tool call"
	}
	if input == "" {
		return title
	}
	return title + ": " + input
}

// contentText pulls plain text out of ACP content, which is either one content
// block ({"type":"text","text":...}) or an array of them, whose text may sit in
// a nested "content" block.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	type block struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Name    string `json:"name"`
		Content *struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	pick := func(b block) string {
		if b.Text != "" {
			return b.Text
		}
		if b.Content != nil && b.Content.Text != "" {
			return b.Content.Text
		}
		return ""
	}
	var one block
	if err := json.Unmarshal(raw, &one); err == nil && (one.Text != "" || one.Content != nil) {
		return pick(one)
	}
	var many []block
	if err := json.Unmarshal(raw, &many); err == nil {
		for _, b := range many {
			if t := pick(b); t != "" {
				return t
			}
		}
	}
	return ""
}

// handleUpdate maps ACP session/update notifications to contract events:
// assistant text becomes "message", tool calls become "tool" and "tool_result".
func (s *session) handleUpdate(params json.RawMessage) {
	var p updateParams
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	ts := s.curTurn()
	turn := 0
	if ts != nil {
		turn = ts.Turn.Turn
	} else {
		// No turn is running and the executor is still sending: the turn it was
		// in ended in an error. The update is recorded as such, with turn 0.
		s.noteOutsideUpdate()
	}
	u := p.Update
	data := map[string]any{"update": u.SessionUpdate}
	if u.ToolCallID != "" {
		data["tool_call_id"] = u.ToolCallID
	}
	if u.Kind != "" {
		data["tool_kind"] = u.Kind
	}
	if u.Status != "" {
		data["status"] = u.Status
	}
	switch u.SessionUpdate {
	case "agent_message_chunk":
		if ts != nil {
			ts.appendText(contentText(u.Content))
		}
	case "tool_call":
		s.flushText(ts)
		input := toolInput(u.RawInput)
		s.log.emit(KindTool, turn, toolLine(u.Title, input), data)
		if input == "" && u.ToolCallID != "" {
			// The input may come with an update: it gets its own line then.
			s.toolsMu.Lock()
			if s.toolTitles == nil {
				s.toolTitles = map[string]string{}
			}
			s.toolTitles[u.ToolCallID] = u.Title
			s.toolsMu.Unlock()
		}
	case "tool_call_update":
		s.toolsMu.Lock()
		title, waiting := s.toolTitles[u.ToolCallID]
		input := toolInput(u.RawInput)
		done := u.Status == "completed" || u.Status == "failed"
		if waiting && (input != "" || done) {
			delete(s.toolTitles, u.ToolCallID)
		}
		s.toolsMu.Unlock()
		if waiting && input != "" {
			s.log.emit(KindTool, turn, toolLine(firstNonEmpty(title, u.Title), input), data)
		}
		if done {
			summary := "tool finished"
			if u.Status == "failed" {
				summary = "tool failed"
			}
			if t := resultLine(u.Content, u.RawOutput); t != "" {
				summary = t
			}
			s.log.emit(KindToolResult, turn, summary, data)
		}
	}
}

// flushText emits the assistant text collected since the last flush, so the
// reading order of text and tool calls is preserved.
func (s *session) flushText(ts *turnState) {
	if ts == nil {
		return
	}
	if tail := ts.takeTail(); tail != "" {
		s.log.emit(KindMessage, ts.Turn.Turn, oneLine(tail, 240), map[string]any{"chars": len(tail)})
	}
}

// handleAgentRequest answers permission requests: a box has no human to ask, so
// boxd picks the first "allow" option, which is what a headless agent run needs.
func (s *session) handleAgentRequest(method string, params json.RawMessage) (any, error) {
	if method != "session/request_permission" {
		return nil, fmt.Errorf("unsupported agent request %q", method)
	}
	var p struct {
		ToolCall struct {
			Title string `json:"title"`
		} `json:"toolCall"`
		Options []struct {
			OptionID string `json:"optionId"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(params, &p)
	choice := ""
	for _, o := range p.Options {
		if strings.HasPrefix(o.Kind, "allow") {
			choice = o.OptionID
			break
		}
	}
	if choice == "" && len(p.Options) > 0 {
		choice = p.Options[0].OptionID
	}
	turn := 0
	if ts := s.curTurn(); ts != nil {
		turn = ts.Turn.Turn
	}
	s.log.emit(KindTool, turn, "permission request: "+oneLine(p.ToolCall.Title, 120), map[string]any{
		"permission": "auto",
		"option":     choice,
	})
	if choice == "" {
		return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil
	}
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": choice}}, nil
}

// discoverRootID finds the transcript a freshly started executor created.
func discoverRootID(adapter Executor, dir string, before []string) string {
	seen := map[string]bool{}
	for _, id := range before {
		seen[id] = true
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var fresh []string
		for _, id := range adapter.TranscriptIDs(dir) {
			if !seen[id] {
				fresh = append(fresh, id)
			}
		}
		if len(fresh) > 0 {
			sort.Sort(sort.Reverse(sort.StringSlice(fresh)))
			return fresh[0]
		}
		if time.Now().After(deadline) {
			return ""
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// openExecutorLog opens the executor's stderr file, trimmed when it is big.
func openExecutorLog(path string) (*os.File, error) {
	if st, err := os.Stat(path); err == nil && st.Size() > 1<<20 {
		_ = os.Remove(path)
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// stop terminates the executor and waits until its exit has been recorded.
func (p *proc) stop(grace time.Duration) {
	p.client.Shutdown(grace)
	select {
	case <-p.watched:
	case <-time.After(10 * time.Second):
	}
	p.closeLog()
}

func (p *proc) closeLog() {
	if p.logFile != nil {
		_ = p.logFile.Close()
		p.logFile = nil
	}
}

// configOption is the part of an ACP config option boxd uses.
type configOption struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Category     string `json:"category"`
	CurrentValue string `json:"currentValue"`
}

// withSessionMarker gives an executor's environment the BOX_SESSION marker of
// its session, replacing any inherited one. The executor's tools and everything
// they start inherit it, which is how a turn's report tells its own processes
// from another session's (stillrunning.go).
func withSessionMarker(env []string, id string) []string {
	return appendFiltered(env, "BOX_SESSION", "BOX_SESSION="+id)
}
