package impl

// SetHandlerError stores err as the error of the handler that runs with
// serverContext, a gorums.ServerContext. It gives package gorumsimpl access to
// state that package gorums does not export. Package gorums sets it when the
// program starts.
var SetHandlerError func(serverContext any, err error)
