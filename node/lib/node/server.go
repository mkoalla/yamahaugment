package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"
	"yamanode/lib"
	"yamanode/lib/recorder"
	"yamanode/lib/settings"

	api "yamanode/lib/api/v1"

	"github.com/go-chi/chi/v5/middleware"
	"gitlab.com/gomidi/midi/v2/drivers"
)

var (
	ErrNodeUnstarted = errors.New("node hasn't been started") //harmless
)

type EdgeNode interface {
	Start() error // blocks; returns http.ErrServerClosed after Stop
	Await() error
	Available() bool
	Stop(context.Context) error
	Restarts() <-chan struct{} // POST /restart
	CancelUploads()            // before Stop, when restarting
}

type Node struct {
	EdgeNode
	server    *http.Server
	handler   *api.Handler
	res       chan error
	available atomic.Bool
}

func (n *Node) Await() error {
	return <-n.res
}
func (n *Node) Available() bool {
	return n.available.Load()
}
func (n *Node) Start() error {
	if !n.available.CompareAndSwap(false, true) {
		return nil
	}
	err := n.server.ListenAndServe()
	lib.Drain(n.res, err)
	return err
}

// stops HTTP (waiting for in-flight requests until ctx expires), then the
// handler: player first, a running recording saved last
func (n *Node) Restarts() <-chan struct{} { return n.handler.Restarts() }
func (n *Node) CancelUploads()            { n.handler.CancelUploads() }

func (n *Node) Stop(ctx context.Context) error {
	var err error
	if n.available.CompareAndSwap(true, false) {
		err = n.server.Shutdown(ctx)
	} else {
		err = ErrNodeUnstarted
	}
	n.handler.Close()
	return err
}

// in may be nil: recording is then unavailable
func New(driver *drivers.Out, in drivers.In, recOpts recorder.Options, config settings.HttpConfig, ports api.PortStatus) (EdgeNode, error) {
	if config.Port == 0 {
		return nil, nil
	}

	r, err := api.NewHandler(driver, in, recOpts, config, ports)
	if err != nil {
		return nil, err
	}
	r.Use(middleware.Logger)
	r.InitRoutes()
	api.InitPlayerWorker(r)

	return &Node{
		server: &http.Server{
			Addr:    fmt.Sprintf(":%d", config.Port),
			Handler: r,
			// a client trickling headers can't hold a connection forever; no
			// overall read timeout, so slow uploads on a LAN still finish
			ReadHeaderTimeout: 10 * time.Second,
		},
		handler: r,
		res:     make(chan error),
	}, nil
}
