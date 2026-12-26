package serve

import "context"

type component struct {
	name  string
	start func(context.Context) error
	stop  func()
}

type hook func(event, name string) error

type running struct {
	component
	cancel context.CancelFunc
}

type lifecycle struct {
	started []running
	hook    hook
}

func (l *lifecycle) start(ctx context.Context, steps ...component) error {
	for _, s := range steps {
		if err := ctx.Err(); err != nil {
			l.stop()
			return err
		}
		if l.hook != nil {
			if err := l.hook("start", s.name); err != nil {
				l.stop()
				return err
			}
		}
		own, cancel := context.WithCancel(context.WithoutCancel(ctx))
		if err := s.start(own); err != nil {
			cancel()
			l.stop()
			return err
		}
		l.started = append(l.started, running{s, cancel})
	}
	return nil
}

func (l *lifecycle) stop() {
	for len(l.started) > 0 {
		s := l.started[len(l.started)-1]
		l.started = l.started[:len(l.started)-1]
		if l.hook != nil {
			_ = l.hook("stop", s.name)
		}
		s.cancel()
		s.stop()
	}
}
