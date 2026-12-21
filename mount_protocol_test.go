package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
	nfsclient "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

func startTestFS(t *testing.T) (*vfs.FS, *vfs.MemStore) {
	t.Helper()
	store := vfs.NewMemStore()
	store.Put("hello.txt", "hello tessera")
	store.Put("dir/nested.txt", "nested")
	dir := t.TempDir()
	fs, err := vfs.New(store, vfs.Options{
		CacheDir:     filepath.Join(dir, "cache"),
		StagingDir:   filepath.Join(dir, "staging"),
		Debounce:     20 * time.Millisecond,
		PollInterval: time.Hour,
		Device:       "testhost",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	return fs, store
}

func TestNFSProtocolAgainstMemStore(t *testing.T) {
	fs, store := startTestFS(t)
	srv, err := startNFS(fs)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	target, err := nfsMountAt(srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := target.Lookup("hello.txt"); err != nil {
		t.Fatalf("nfs lookup hello.txt: %v", err)
	}
	if _, _, err := target.Lookup("dir"); err != nil {
		t.Fatalf("nfs lookup dir: %v", err)
	}
	f, err := target.Open("hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello tessera" {
		t.Fatalf("nfs read = %q", data)
	}
	if _, err := target.Create("written.txt", 0644); err != nil {
		t.Fatal(err)
	}
	wf, err := target.OpenFile("written.txt", 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wf.Write([]byte("from nfs")); err != nil {
		t.Fatal(err)
	}
	_ = wf.Close()
	if err := fs.FlushNow("written.txt"); err != nil {
		t.Fatal(err)
	}
	got, ok := store.Content("written.txt")
	if !ok || got != "from nfs" {
		t.Fatalf("nfs write = %q ok=%v", got, ok)
	}
}

func TestWebDAVProtocolAgainstMemStore(t *testing.T) {
	fs, store := startTestFS(t)
	srv, err := startWebDAV(fs, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	base := "http://" + srv.addr
	resp, err := http.Get(base + "/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello tessera" {
		t.Fatalf("webdav GET %d %q", resp.StatusCode, body)
	}

	req, _ := http.NewRequest(http.MethodPut, base+"/put.txt", bytes.NewReader([]byte("from dav")))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("webdav PUT status %d", resp.StatusCode)
	}
	if err := fs.FlushNow("put.txt"); err != nil {
		t.Fatal(err)
	}
	got, ok := store.Content("put.txt")
	if !ok || got != "from dav" {
		t.Fatalf("webdav write = %q ok=%v", got, ok)
	}

	req, _ = http.NewRequest("MKCOL", base+"/newdir", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != 405 {
		t.Fatalf("MKCOL status %d", resp.StatusCode)
	}
}

func TestParseMountArgs(t *testing.T) {
	o, err := parseMountArgs([]string{"photos", "/mnt/tessera", "--cache-size", "64MB", "--protocol", "nfs", "--read-only"})
	if err != nil {
		t.Fatal(err)
	}
	if o.prefix != "photos" || o.mountpoint != "/mnt/tessera" || o.protocol != "nfs" || !o.readOnly {
		t.Fatalf("%+v", o)
	}
	if o.cacheSize != 64<<20 {
		t.Fatalf("cache size %d", o.cacheSize)
	}
}

func TestMountHelpRegistered(t *testing.T) {
	if commandHelp["mount"] == "" || commandHelp["unmount"] == "" {
		t.Fatal("mount help missing")
	}
}

func TestChooseProtocolAuto(t *testing.T) {
	p, err := chooseProtocol("auto")
	if err != nil {
		t.Fatal(err)
	}
	if p == "" {
		t.Fatal("empty protocol")
	}
}

// nfsMountAt talks MOUNT+NFS to the ephemeral localhost port used by go-nfs.
// The stock DialMount helper always asks the portmapper on port 111.
func nfsMountAt(addr string) (*nfsclient.Target, error) {
	client, err := rpc.DialTCP("tcp", addr, false)
	if err != nil {
		return nil, err
	}
	auth := rpc.NewAuthUnix("tessera", 0, 0).Auth()
	type mountReq struct {
		rpc.Header
		Dirpath string
	}
	res, err := client.Call(&mountReq{
		Header: rpc.Header{
			Rpcvers: 2,
			Prog:    nfsclient.MountProg,
			Vers:    nfsclient.MountVers,
			Proc:    nfsclient.MountProc3MNT,
			Cred:    auth,
			Verf:    rpc.AuthNull,
		},
		Dirpath: "/",
	})
	if err != nil {
		client.Close()
		return nil, err
	}
	stat, err := xdr.ReadUint32(res)
	if err != nil {
		client.Close()
		return nil, err
	}
	if stat != nfsclient.MNT3Ok {
		client.Close()
		return nil, fmt.Errorf("mount status %d", stat)
	}
	fh, err := xdr.ReadOpaque(res)
	if err != nil {
		client.Close()
		return nil, err
	}
	target, err := nfsclient.NewTargetWithClient(client, auth, fh, "/", 2*time.Second)
	if err != nil {
		client.Close()
		return nil, err
	}
	return target, nil
}

// silence unused imports if a platform skips a helper
var _ = os.O_RDONLY
