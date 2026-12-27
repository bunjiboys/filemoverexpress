package main

import (
	"github.com/wailsapp/wails/v3/pkg/application"
)

// registerDaemonStream serves server-streaming RPCs to the page over a Wails stream. A Wails stream
// is point-to-point, ordered and lossless, and it closes with the page, so a stream of a page that
// went away does not keep running.
func registerDaemonStream(app *application.App, proxy *DaemonProxy) {
	app.HandleStream(daemonStreamName, func(c *application.StreamConn) {
		proxy.serveStream(c)
	})
}
