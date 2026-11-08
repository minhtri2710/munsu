package task

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/minhtri2710/munsu/internal/asset"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
)

func (e Env) rolePrompt(role string, p []byte) ([]byte, error) {
	for _, u := range e.Config.Prompts {
		for _, r := range u.Roles {
			if r != role {
				continue
			}
			b, err := userPrompt(e.Home, u.File)
			switch {
			case errors.Is(err, fs.ErrNotExist), errors.Is(err, store.ErrNotRegular):
				return nil, refusal.Lead(fmt.Sprintf("config.yaml prompts file %s for role %s: ", u.File, role), err, "")
			case err != nil:
				return nil, refusal.Lead(fmt.Sprintf("config.yaml prompts file %s for role %s: ", u.File, role), err, fixCheck)
			}
			p = fmt.Appendf(p, "\n## %s\n\n%s", u.File, b)
		}
	}
	return p, nil
}

// prompts are the config prompts files: user files only, read without following a link.
var prompts = asset.Kind{Read: func(path string) ([]byte, error) { return store.ReadNoFollow(path, 1<<20) }}

func userPrompt(h store.Home, file string) ([]byte, error) {
	b, _, err := prompts.Load(h.Prompts(), file)
	switch {
	case errors.Is(err, asset.ErrNotPlain):
		return nil, fmt.Errorf("%q is not a plain file name in %s", file, h.Prompts())
	case errors.Is(err, fs.ErrNotExist):
		return nil, &refusal.Refusal{Why: file + " is not in " + h.Prompts() + "/", Step: "add it there, or drop it from prompts with " + EditConfig, Cause: fs.ErrNotExist}
	}
	return b, err
}

// EditConfig is how a step changes config.yaml without a terminal: the form needs one.
const EditConfig = "munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"

// FixConfig is the step for a config.yaml that does not load.
const FixConfig = "fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check"
