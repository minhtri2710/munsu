package task

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// NoticeKind is a kind of notice munsu posts: word, its key's first part; hooks, whether it runs
// the notice hooks once it is first linked into a pane lead's inbox; seated, whether its key
// names a seat of the task it is about, right after that task's uuid; human, whether only the
// Human can clear it. A variant of a kind shares its word and rules and adds part, a fixed word
// after the key's first at rest values.
type NoticeKind struct {
	word                 string
	hooks, seated, human bool
	part                 string
	at                   int
}

// noticeKinds are the kinds ParseNoticeKey reads, in the order declare saw them; a variant's word
// is read as its kind's.
var noticeKinds []NoticeKind

// declare is kind k, which ParseNoticeKey reads unless it is a variant.
func declare(k NoticeKind) NoticeKind {
	if k.part == "" {
		noticeKinds = append(noticeKinds, k)
	}
	return k
}

var (
	NoticeExit      = declare(NoticeKind{word: "exit", hooks: true, seated: true})
	NoticeAttention = declare(NoticeKind{word: "attention", hooks: true, seated: true, human: true})
	// NoticeAttentionExited is an attention code a seat showed as it exited: its exit is the
	// incident, one per generation.
	NoticeAttentionExited = declare(NoticeKind{word: "attention", hooks: true, seated: true, human: true, part: "exit", at: 1})
	// NoticeAttentionUnrecorded is a live code seat.yaml could not record, one per generation
	// and code.
	NoticeAttentionUnrecorded = declare(NoticeKind{word: "attention", hooks: true, seated: true, human: true, part: "unrecorded", at: 2})
	NoticeAnswered            = declare(NoticeKind{word: "answered", hooks: true, seated: true})
	NoticeSilent              = declare(NoticeKind{word: "silent", hooks: true, seated: true})
	NoticeFailed              = declare(NoticeKind{word: "failed", hooks: true, seated: true})
	NoticeUncertain           = declare(NoticeKind{word: "uncertain", hooks: true, seated: true})
	NoticeStuck               = declare(NoticeKind{word: "stuck", seated: true})
	NoticeNudge               = declare(NoticeKind{word: "nudge", hooks: true, seated: true})
	NoticeDecide              = declare(NoticeKind{word: "decide", hooks: true})
	NoticeStalled             = declare(NoticeKind{word: "stalled", hooks: true})
	NoticeCouncil             = declare(NoticeKind{word: "council", hooks: true})
	NoticeUndelivered         = declare(NoticeKind{word: "undelivered", hooks: true, seated: true})
	// NoticeUndeliveredEnded names the mail an ended seat never read.
	NoticeUndeliveredEnded = declare(NoticeKind{word: "undelivered", hooks: true, seated: true, part: "end", at: 2})
	// NoticeUndeliveredHeld names the mail a seat no ring reaches keeps waiting, as one busy or
	// typed in, one per such spell.
	NoticeUndeliveredHeld = declare(NoticeKind{word: "undelivered", hooks: true, seated: true, part: "held", at: 2})
	// NoticeUndeliveredStopped names the mail a seat a stop ended never read.
	NoticeUndeliveredStopped = declare(NoticeKind{word: "undelivered", hooks: true, seated: true, part: "stop"})
	NoticeHeld               = declare(NoticeKind{word: "held", hooks: true, seated: true, human: true})
	NoticeSpawn              = declare(NoticeKind{word: "spawn", hooks: true, seated: true})
	NoticeClose              = declare(NoticeKind{word: "close", hooks: true})
	NoticeRepair             = declare(NoticeKind{word: "repair"})
	NoticeLate               = declare(NoticeKind{word: "late", seated: true})
	NoticeHandin             = declare(NoticeKind{word: "handin", seated: true})
	NoticeRetrying           = declare(NoticeKind{word: "retrying", seated: true})
	NoticeStopped            = declare(NoticeKind{word: "stopped"})
	// NoticeRefusedMail is a seat's message munsu refused.
	NoticeRefusedMail = declare(NoticeKind{word: "refused", seated: true, part: "mail"})
	// The answers to a seat's request, and to its refused hand-in.
	NoticeRefused = declare(NoticeKind{word: "refused", seated: true})
	NoticeSpawned = declare(NoticeKind{word: "spawned", seated: true})
	NoticeStarted = declare(NoticeKind{word: "started", seated: true})
	NoticeManaged = declare(NoticeKind{word: "managed", seated: true})
	NoticePlanned = declare(NoticeKind{word: "planned", seated: true})
	// NoticeExchange is one settled leg of an exchange, keyed by the leg's seat and the exchange;
	// NoticeExchangeAll is an all exchange's every leg, keyed by its requester.
	NoticeExchange    = declare(NoticeKind{word: "exchange", seated: true})
	NoticeExchangeAll = declare(NoticeKind{word: "exchange", seated: true, part: "all", at: 1})
)

// HookKinds are the kinds that run the notice hooks.
func HookKinds() []NoticeKind {
	return slices.DeleteFunc(slices.Clone(noticeKinds), func(k NoticeKind) bool { return !k.hooks })
}

func pluginKind(word string) NoticeKind { return NoticeKind{word: word} }

func (k NoticeKind) String() string { return k.word }

func (k NoticeKind) Hooks() bool { return k.hooks }

func (k NoticeKind) Seated() bool { return k.seated }

func (k NoticeKind) NeedsHuman() bool { return k.human }

// NoticeKey is a notice's key, which names its file in an inbox and makes it once-only: Kind,
// the task it is about (ID and UUID), Seat for a seated kind, and Rest, which tells one notice
// of that kind and seat from another.
type NoticeKey struct {
	Kind     NoticeKind
	ID, UUID string
	Seat     string
	Rest     []string
}

// String is the key as a file name: its parts joined by taskdir.NoticeName. The uuid keeps it
// apart from the notices and acks of an earlier task of the same id, which a parent seat's
// inbox keeps after that task stops.
func (k NoticeKey) String() string {
	s := []string{k.Kind.word, k.ID, k.UUID}
	if k.Kind.seated {
		s = append(s, k.Seat)
	}
	rest := k.Rest
	if k.Kind.part != "" {
		rest = slices.Insert(slices.Clone(rest), k.Kind.at, k.Kind.part)
	}
	return taskdir.NoticeName(append(s, rest...)...)
}

func (t *Task) NoticeKey(kind NoticeKind, seat string, rest ...any) NoticeKey {
	k := NoticeKey{Kind: kind, ID: t.ID, UUID: t.UUID, Seat: seat}
	for _, p := range rest {
		k.Rest = append(k.Rest, fmt.Sprint(p))
	}
	return k
}

// ParseNoticeKey reads a key from its file name, as String wrote it: a variant's part stays in
// Rest, so String gives name back. ok is false for a name with fewer parts than its kind's key
// has. A word that is no core kind's reads as a plugin's kind.
func ParseNoticeKey(name string) (k NoticeKey, ok bool) {
	parts := taskdir.NoticeParts(name)
	if len(parts) < 3 {
		return NoticeKey{}, false
	}
	k = NoticeKey{Kind: pluginKind(parts[0]), ID: parts[1], UUID: parts[2], Rest: parts[3:]}
	if i := slices.IndexFunc(noticeKinds, func(c NoticeKind) bool { return c.word == parts[0] }); i >= 0 {
		k.Kind = noticeKinds[i]
	}
	if k.Kind.seated {
		if len(k.Rest) == 0 {
			return NoticeKey{}, false
		}
		k.Seat, k.Rest = k.Rest[0], k.Rest[1:]
	}
	return k, true
}

// noticeKey is the key plugin notice n is posted under: its kind and a hash of the plugin, kind,
// to, text and, but for a tick, which repeats, the event, so each event of a hook delivers its
// notice once and a tick's same text is delivered once per task. The key never starts with -,
// so no command reads its file name as a flag.
func (t *Task) noticeKey(n plugin.Notice) NoticeKey {
	event := n.Event
	if n.Hook.Repeats() {
		event = ""
	}
	sum := sha256.Sum256([]byte(n.Plugin + "\x00" + n.Kind + "\x00" + cmp.Or(n.To, taskdir.Lead) + "\x00" + n.Text + "\x00" + event))
	kind := strings.TrimLeft(strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' {
			return c
		}
		return -1
	}, n.Kind), "-")
	return t.NoticeKey(pluginKind(cmp.Or(kind, "notice")), "", hex.EncodeToString(sum[:6]))
}

// CloseKey is the key of t's notice that its round n did not open cleanly, told apart by why.
func (t *Task) CloseKey(n int, why string) NoticeKey {
	return t.NoticeKey(NoticeClose, "", fmt.Sprintf("r%d", n), why)
}

// FailKey is the key of the notice to by's lead that seat of task id, or with seat "" its round
// n, failed for cause, as request req, its file name's uuid, of a seat of by asked. about is id's
// task when it loads: the key is its own, the seat's of generation gen or the round's with
// cause's hash. An id that does not load is keyed on by, of kind close, with id and req, which a
// replay keeps and a new request changes, and cause's hash for the generation it cannot read.
// A request uuid holds no "_", so the part counts keep every key apart.
func (by *Task) FailKey(about *Task, id, req, seat string, gen, n int, cause error) NoticeKey {
	s := sha256.Sum256([]byte(cause.Error()))
	sum := hex.EncodeToString(s[:6])
	switch {
	case about != nil && seat != "":
		return about.NoticeKey(NoticeSpawn, seat, gen)
	case about != nil:
		return about.CloseKey(n, sum)
	case seat != "":
		return by.NoticeKey(NoticeClose, "", id, req, seat, sum)
	}
	return by.NoticeKey(NoticeClose, "", id, req, sum)
}
