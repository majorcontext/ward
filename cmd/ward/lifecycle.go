package main

import "context"

type component struct {
	name  string
	start func(context.Context) error
	stop  func()
}

type hook func(event, name string) error

type lifecycle struct {
	cancel  context.CancelFunc
	started []component
	hook    hook
}

func (l *lifecycle) start(ctx context.Context, steps ...component) error {
	for _, s := range steps {
		if l.hook != nil {
			if err := l.hook("start", s.name); err != nil {
				l.stop()
				return err
			}
		}
		if err := s.start(ctx); err != nil {
			l.stop()
			return err
		}
		l.started = append(l.started, s)
	}
	return nil
}

func (l *lifecycle) stop() {
	l.cancel()
	for len(l.started) > 0 {
		s := l.started[len(l.started)-1]
		l.started = l.started[:len(l.started)-1]
		if l.hook != nil {
			_ = l.hook("stop", s.name)
		}
		s.stop()
	}
}
