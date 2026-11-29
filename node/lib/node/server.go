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
	Start()
	Await() error
	Available() bool
	Stop(context.Context) error
}

type Node struct {
	EdgeNode
	server    *http.Server
	res       chan error
	available atomic.Bool
}

func (n *Node) Await() error {
	return <-n.res
}
func (n *Node) Available() bool {
	return n.available.Load()
}
func (n *Node) Start() {
	if !n.available.CompareAndSwap(false, true) {
		return
	}
	lib.Drain(n.res, n.server.ListenAndServe())
}
func (n *Node) Stop(ctx context.Context) error {
	if !n.available.CompareAndSwap(true, false) {
		return ErrNodeUnstarted //not started
	}
	return n.server.Shutdown(ctx)
}

// in may be nil: recording is then unavailable
func New(driver *drivers.Out, in drivers.In, recOpts recorder.Options, config settings.HttpConfig) (EdgeNode, error) {
	if config.Port == 0 {
		return nil, nil
	}

	r, err := api.NewHandler(driver, in, recOpts, config)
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
		res: make(chan error),
	}, nil
}
