// Package events is the typed bus the backend uses to push events to the
// frontend. Each package defines its own event names and payload structs
// (Name[Payload]) and sends them with Emit; main.go registers every event
// with Wails. Only WorkspaceChanged lives here because several packages emit it.
package events

import "sync/atomic"

// Name is the name of an event. Its type says what data the event carries,
// so Emit with the wrong data doesn't compile.
type Name[Data any] string

// WorkspaceChanged tells the frontend to reload a workspace after a change
// that has no narrower event of its own.
const WorkspaceChanged Name[Workspace] = "workspace:changed"

// Workspace names the workspace that changed.
type Workspace struct {
	Workspace string `json:"workspace"`
}

// emitter is wired by main.go to Wails' event bus. Tests leave it unset.
var emitter atomic.Pointer[func(name string, data any)]

// SetEmitter sets where Emit sends events. main.go points it at Wails;
// tests leave it unset and Emit does nothing.
func SetEmitter(emit func(name string, data any)) {
	if emit == nil {
		emitter.Store(nil)
		return
	}
	emitter.Store(&emit)
}

// Emit sends an event to the frontend. Tests run without a Wails app, and
// there it does nothing.
func Emit[Data any](name Name[Data], data Data) {
	if emit := emitter.Load(); emit != nil {
		(*emit)(string(name), data)
	}
}
