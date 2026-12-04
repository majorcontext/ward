package mirror

import (
	"context"
	"errors"

	"github.com/majorcontext/motte/api"
	"github.com/majorcontext/motte/client"
)

const catchUpPage = 1000

// catchUp reads the events after the stored cursor until a page has none. A cursor that motte cannot serve is a Reset.
func (e *Engine) catchUp(ctx context.Context, version int64) error {
	c := e.motte.operator()
	for {
		svc, err := e.store.Service(ctx)
		if err != nil {
			return err
		}
		evs, cursor, err := c.Events(ctx, svc.EventsCursor, catchUpPage)
		if errors.Is(err, client.ErrEventsPruned) || errors.Is(err, client.ErrInvalidBody) {
			e.log.Warn("event cursor refused, resetting")
			if err := e.reset(ctx, 0); err != nil {
				return err
			}
			return e.finishCatchUp(ctx, version)
		}
		if err != nil {
			return err
		}
		if len(evs) == 0 {
			return e.finishCatchUp(ctx, version)
		}
		byMirror := map[string][]api.Event{}
		var names []string
		for _, ev := range evs {
			for _, m := range e.mirrorsOf(ev) {
				if byMirror[m] == nil {
					names = append(names, m)
				}
				byMirror[m] = append(byMirror[m], ev)
			}
		}
		for _, m := range names {
			if err := e.store.Triggers(ctx, m, byMirror[m], e.clock.Now()); err != nil {
				return err
			}
		}
		if err := e.store.RecordPage(ctx, evs, cursor); err != nil {
			return err
		}
		e.signalMirrors(names)
	}
}

func (e *Engine) finishCatchUp(ctx context.Context, version int64) error {
	if err := e.store.ClearWant(ctx, ServiceScope, WantCatchUp, version); err != nil {
		return err
	}
	e.notify("catchup", "")
	return nil
}
