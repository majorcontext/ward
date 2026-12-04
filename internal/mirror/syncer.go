package mirror

import "errors"

import "github.com/majorcontext/ward/internal/syncer"

// ErrorClass is the class of a failed call of a Syncer.
func ErrorClass(err error) Class {
	var se *syncer.SourceError
	var le *syncer.LocalError
	switch {
	case errors.As(err, &le):
		return ClassLocal
	case errors.As(err, &se):
		if se.Transport {
			return ClassMotte
		}
		return ClassLocal
	}
	return classifyRemote(err)
}
