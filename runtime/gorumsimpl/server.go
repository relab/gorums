package gorumsimpl

import (
	"github.com/relab/gorums"
	"github.com/relab/gorums/internal/impl"
)

// SetHandlerError makes err the error of the handler that runs with ctx. A
// server method without an error result uses SetHandlerError to reply with an
// error. SetHandlerError has no effect if ctx belongs to no handler.
//
// It is for generated code only and may change.
func SetHandlerError(ctx gorums.ServerContext, err error) {
	impl.SetHandlerError(ctx, err)
}
