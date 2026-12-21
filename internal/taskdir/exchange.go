package taskdir

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

// Return is how an exchange's requester hears of its legs: a notice per settled leg, or one
// notice once every leg is settled.
type Return string

const (
	ReturnEach Return = "each"
	ReturnAll  Return = "all"
)

// LegState is how a leg settled: its seat replied, its deadline passed first, or its seat
// ended first.
type LegState string

const (
	LegReplied LegState = "replied"
	LegExpired LegState = "expired"
	LegLost    LegState = "lost"
)

const (
	// MaxLegs is the most seats one exchange asks.
	MaxLegs = 8
	// ExchangeText is the most bytes of an exchange's ask and of each reply, so an all notice
	// holds every reply whole.
	ExchangeText = 4 << 10
)

// Exchange is exchanges/<id>/exchange.yaml, written once by its opener's munsu: From, lead or a
// seat of the task, asks each seat of To for one reply. Task is the uuid of the task it was
// opened in. A child, opened by a seat its Parent asked, carries its chain's Root and its Depth
// below it; a root with a Budget caps the legs its whole chain asks, its own included.
type Exchange struct {
	ID       string    `yaml:"id"`
	Task     string    `yaml:"task"`
	Root     string    `yaml:"root,omitempty"`
	Parent   string    `yaml:"parent,omitempty"`
	Depth    int       `yaml:"depth,omitempty"`
	Budget   int       `yaml:"budget,omitempty"`
	From     string    `yaml:"from"`
	To       []string  `yaml:"to"`
	Return   Return    `yaml:"return"`
	Opened   time.Time `yaml:"opened"`
	Deadline time.Time `yaml:"deadline,omitempty"`
	Text     string    `yaml:"text"`
}

// Leg is exchanges/<id>/legs/<seat>.yaml, the leg's single-use return slot: its replying seat's
// munsu or the watcher creates it once, and no one writes it again.
type Leg struct {
	State LegState  `yaml:"state"`
	At    time.Time `yaml:"at"`
	Text  string    `yaml:"text,omitempty"`
	Why   string    `yaml:"why,omitempty"`
}

func (d Dir) Exchanges() string               { return d.at("exchanges") }
func (d Dir) Exchange(id string) string       { return d.at("exchanges", id, "exchange.yaml") }
func (d Dir) Leg(id, seat string) string      { return d.at("exchanges", id, "legs", seat+".yaml") }
func (d Dir) ExchangeClosed(id string) string { return d.at("exchanges", id, "closed") }
func (d Dir) exchangeLegs(id string) string   { return d.at("exchanges", id, "legs") }

// ChainSpent is exchanges/<root>/spent.yaml, the legs root's children have taken of its budget.
func (d Dir) ChainSpent(root string) string { return d.at("exchanges", root, "spent.yaml") }

type spent struct {
	Legs int `yaml:"legs"`
}

// Spent is the legs root's children have taken of its budget; none is 0.
func (d Dir) Spent(root string) (int, error) {
	var s spent
	err := d.readYAML(d.ChainSpent(root), 4<<10, &s)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return 0, nil
	case err == nil && s.Legs < 0:
		err = fmt.Errorf("%s: legs %d is under 0", d.ChainSpent(root), s.Legs)
	}
	return s.Legs, err
}

// Left is the legs of budget root's chain has left: its budget less its own legs and those its
// children took.
func (d Dir) Left(root Exchange) (int, error) {
	s, err := d.Spent(root.ID)
	return root.Budget - len(root.To) - s, err
}

// BudgetError is a child refused for asking more legs than its chain has left.
type BudgetError struct{ Left, Want int }

func (b *BudgetError) Error() string {
	return fmt.Sprintf("its chain has %d legs of budget left, and it asks %d", b.Left, b.Want)
}

// Spend takes n legs of root's budget for a child about to be recorded, under the flock of
// root's dir, so siblings opened at once never take more than it holds. The take is written
// before the child is, so a crash between them leaves the legs spent: the chain fails closed.
func (d Dir) Spend(root Exchange, n int) error {
	if n < 0 {
		return fmt.Errorf("spend %d legs: must not be negative", n)
	}
	f, err := store.LockFile(syscall.LOCK_EX, func() (*os.File, error) {
		return d.OpenFile(d.at("exchanges", root.ID), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	})
	if err != nil {
		return err
	}
	defer store.Unflock(f)
	s, err := d.Spent(root.ID)
	if err != nil {
		return err
	}
	left := root.Budget - len(root.To) - s
	if n > left {
		return &BudgetError{Left: left, Want: n}
	}
	return d.WriteYAML(d.ChainSpent(root.ID), spent{Legs: s + n})
}

// OpenExchange writes x's exchange.yaml once; an id already open is fs.ErrExist.
func (d Dir) OpenExchange(x Exchange) error {
	data, err := yaml.Marshal(x)
	if err != nil {
		return err
	}
	if err := d.Mkdir(d.exchangeLegs(x.ID)); err != nil {
		return err
	}
	return d.WriteFileExcl(d.Exchange(x.ID), data, 0o600)
}

func (d Dir) ReadExchange(id string) (Exchange, error) {
	var x Exchange
	return x, d.readYAML(d.Exchange(id), 64<<10, &x)
}

// Settle fills seat's slot of exchange id with l, once: a slot already filled is fs.ErrExist.
func (d Dir) Settle(id, seat string, l Leg) error {
	data, err := yaml.Marshal(l)
	if err != nil {
		return err
	}
	return d.WriteFileExcl(d.Leg(id, seat), data, 0o600)
}

// ReadLeg is seat's settled leg of exchange id; an unsettled one is fs.ErrNotExist.
func (d Dir) ReadLeg(id, seat string) (Leg, error) {
	var l Leg
	return l, d.readYAML(d.Leg(id, seat), 64<<10, &l)
}

// Legs are x's settled legs by seat; a leg not in it is unsettled.
func (d Dir) Legs(x Exchange) (map[string]Leg, error) {
	out := map[string]Leg{}
	for _, s := range x.To {
		l, err := d.ReadLeg(x.ID, s)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return out, err
		default:
			out[s] = l
		}
	}
	return out, nil
}

// ExchangeIDs lists the exchanges in d by id, the closed ones too when closed is set; a name
// that is no uuid is no exchange.
func (d Dir) ExchangeIDs(closed bool) ([]string, error) {
	if d == "" {
		return nil, nil
	}
	var ids []string
	err := d.do(func(rt *os.Root, r []string) error {
		ents, err := readDirAt(rt, r[0])
		if err != nil {
			return err
		}
		for _, e := range ents {
			if !e.IsDir() || !IsMail(e.Name()) {
				continue
			}
			if closed {
				ids = append(ids, e.Name())
				continue
			}
			if _, cerr := rt.Lstat(filepath.Join(r[0], e.Name(), "closed")); errors.Is(cerr, fs.ErrNotExist) {
				ids = append(ids, e.Name())
			}
		}
		return nil
	}, d.Exchanges())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return ids, err
}

// IsClosed is whether exchange id is closed.
func (d Dir) IsClosed(id string) (bool, error) {
	if d == "" {
		return false, nil
	}
	_, err := d.lstat(d.ExchangeClosed(id))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// CloseExchange marks exchange id done: every leg settled and the requester told.
func (d Dir) CloseExchange(id string) error {
	err := d.WriteFileExcl(d.ExchangeClosed(id), nil, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	return err
}

// Settled is whether every leg of x is in legs.
func (x Exchange) Settled(legs map[string]Leg) bool {
	return !slices.ContainsFunc(x.To, func(s string) bool { _, ok := legs[s]; return !ok })
}

// Expired is whether x has a deadline and now is at or past it.
func (x Exchange) Expired(now time.Time) bool { return !x.Deadline.IsZero() && !now.Before(x.Deadline) }

// Subject is the ask's first line, cut, which a notice names the exchange by.
func (x Exchange) Subject() string {
	line, _, _ := strings.Cut(strings.TrimSpace(x.Text), "\n")
	if len(line) > 60 {
		line = strings.ToValidUTF8(line[:60], "") + "..."
	}
	return line
}
