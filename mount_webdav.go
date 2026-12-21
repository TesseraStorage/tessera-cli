package main

import (
	"fmt"
	"net"
	"net/http"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
	"golang.org/x/net/webdav"
)

type webdavMount struct {
	srv  *http.Server
	ln   net.Listener
	addr string
}

func startWebDAV(fs *vfs.FS, addr string) (*webdavMount, error) {
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("could not start the local WebDAV server: %w", err)
	}
	h := &webdav.Handler{
		FileSystem: &webdavFS{fs: fs},
		LockSystem: webdav.NewMemLS(),
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	return &webdavMount{srv: srv, ln: ln, addr: ln.Addr().String()}, nil
}

func (w *webdavMount) Close() error {
	if w == nil {
		return nil
	}
	if w.srv != nil {
		_ = w.srv.Close()
	}
	if w.ln != nil {
		return w.ln.Close()
	}
	return nil
}
