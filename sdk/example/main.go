// Command example is a munsu plugin on package sdk: it keeps a ledger of hand-ins in a file. Its one
// effect is an append to the file its config names, so it stands in for a call to an outside tool.
// To try it, build it as ledger beside plugin.yaml in ~/.munsu/plugins/ledger/, set
// projects.<project>.plugin_keys.ledger.file to an absolute path and run munsu plugin enable ledger.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/minhtri2710/munsu/sdk"
)

func main() { sdk.Main(handle) }

func handle(r sdk.Request) (sdk.Response, error) {
	var cfg struct {
		File string `json:"file"`
	}
	if err := json.Unmarshal(r.Config, &cfg); err != nil {
		return sdk.Response{}, fmt.Errorf("config: %w", err)
	}
	if !filepath.IsAbs(cfg.File) {
		return sdk.Response{Refuse: "set plugin_keys.ledger.file to an absolute path"}, nil
	}
	if r.Hook == "doctor" {
		return sdk.Response{OK: true, Checks: []string{"the ledger is " + cfg.File}}, nil
	}
	var c sdk.TaskContext
	if err := json.Unmarshal(r.Context, &c); err != nil {
		return sdk.Response{}, fmt.Errorf("context: %w", err)
	}
	switch {
	case r.Hook == "done" && c.Sha != nil:
		return sdk.Response{OK: true}, record(cfg.File, r.Event, c.Task+" "+*c.Sha)
	case r.Command == "ledger":
		n, err := count(cfg.File, c.Task)
		return sdk.Response{OK: true, Notices: []sdk.Notice{{Kind: "ledger", Text: fmt.Sprintf("%d hand-ins of %s", n, c.Task)}}}, err
	}
	return sdk.Response{}, fmt.Errorf("no answer for hook %q, command %q", r.Hook, r.Command)
}

// record appends "<event> <entry>" unless the event is there. That is safe for done, whose event is
// one hand-in request, repeated when munsu asks again; it is not for every hook, see
// sdk.Request.Event. It takes no lock, so it does not cover two calls of one event at once, which
// a watcher killed during the call and its successor can make.
func record(file, event, entry string) error {
	ls, err := lines(file)
	if err != nil {
		return err
	}
	for _, l := range ls {
		if strings.HasPrefix(l, event+" ") {
			return nil
		}
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%s %s\n", event, entry)
	return errors.Join(err, f.Close())
}

func count(file, task string) (n int, err error) {
	ls, err := lines(file)
	for _, l := range ls {
		if f := strings.Fields(l); len(f) == 3 && f[1] == task {
			n++
		}
	}
	return n, err
}

func lines(file string) ([]string, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return strings.Split(string(data), "\n"), err
}
