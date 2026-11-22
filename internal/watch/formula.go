package watch

import "github.com/minhtri2710/munsu/internal/formula"

func (w *watcher) formulas() {
	w.job("formulas", key{"formulas", ""}, func() {
		ctx, e, log := w.ctx, w.e, w.log
		w.off(func() { formula.Poll(ctx, e, log) })
	})
}
