package main

import (
	"context"

	"github.com/wailsapp/wails/v3/pkg/application"
)

type (
	// wailsEmitter sends events through the Wails application.
	wailsEmitter struct {
		app *application.App
	}
)

func (e wailsEmitter) Emit(name string, data any) {
	e.app.Event.Emit(name, data)
}

// ServiceStartup is called by Wails when the service is initialized.
func (p *DaemonProxy) ServiceStartup(_ context.Context, _ application.ServiceOptions) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.emitter == nil {
		p.emitter = wailsEmitter{app: application.Get()}
	}
	return nil
}
