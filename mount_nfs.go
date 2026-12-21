package main

import (
	"fmt"
	"net"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
	nfs "github.com/willscott/go-nfs"
	nfshelper "github.com/willscott/go-nfs/helpers"
)

type nfsMount struct {
	ln   net.Listener
	addr string
}

func startNFS(fs *vfs.FS) (*nfsMount, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("could not start the local NFS server: %w", err)
	}
	handler := nfshelper.NewNullAuthHandler(newBillyFS(fs))
	cached := nfshelper.NewCachingHandler(handler, 1024)
	go func() {
		_ = nfs.Serve(ln, cached)
	}()
	return &nfsMount{ln: ln, addr: ln.Addr().String()}, nil
}

func (n *nfsMount) Close() error {
	if n == nil || n.ln == nil {
		return nil
	}
	return n.ln.Close()
}

func nfsPort(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return port
}
