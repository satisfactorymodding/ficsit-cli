package disk

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func TestSFTPReconnect(t *testing.T) {
	addr := startReconnectTestServer(t)
	remote, err := newSFTP("sftp://user:pass@" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	d := remote.(*sftpDisk)
	t.Cleanup(func() { _ = d.conn.ssh.Close() })

	file := filepath.Join(t.TempDir(), "mod.txt")
	if err := d.Write(file, []byte("before disconnect")); err != nil {
		t.Fatal(err)
	}
	old := d.conn
	if err := old.ssh.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.done:
	case <-time.After(5 * time.Second):
		t.Fatal("SFTP client did not observe the disconnected session")
	}

	exists, err := d.Exists(file)
	if err != nil || !exists {
		t.Fatalf("after reconnect, stat returned exists=%t, err=%v", exists, err)
	}
	if err := d.Write(file, []byte("after reconnect")); err != nil {
		t.Fatal(err)
	}
	data, err := d.Read(file)
	if err != nil || string(data) != "after reconnect" {
		t.Fatalf("after reconnect, read returned data=%q, err=%v", data, err)
	}
}

func startReconnectTestServer(t *testing.T) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{
		PasswordCallback: func(user ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if user.User() == "user" && string(password) == "pass" {
				return nil, nil
			}
			return nil, errors.New("invalid credentials")
		},
	}
	config.AddHostKey(signer)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveReconnectTestSFTP(conn, config)
		}
	}()
	return listener.Addr().String()
}

func serveReconnectTestSFTP(conn net.Conn, config *ssh.ServerConfig) {
	defer conn.Close()
	sshConn, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer sshConn.Close()
	go ssh.DiscardRequests(requests)

	open, ok := <-channels
	if !ok {
		return
	}
	channel, requests, err := open.Accept()
	if err != nil {
		return
	}
	defer channel.Close()

	request, ok := <-requests
	if !ok || request.Type != "subsystem" {
		return
	}
	var subsystem struct{ Name string }
	if ssh.Unmarshal(request.Payload, &subsystem) != nil || subsystem.Name != "sftp" {
		_ = request.Reply(false, nil)
		return
	}
	_ = request.Reply(true, nil)
	go ssh.DiscardRequests(requests)
	server, err := sftp.NewServer(channel)
	if err == nil {
		_ = server.Serve()
	}
}
