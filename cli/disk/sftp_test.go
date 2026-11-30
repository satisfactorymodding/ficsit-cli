package disk

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/MarvinJWendt/testza"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func TestSFTPAuth(t *testing.T) {
	key, signer := newTestKey(t)
	addr := startSFTPServer(t, signer.PublicKey())
	dir := t.TempDir()

	// An empty home and no agent, so only what each case sets up can authenticate
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SSH_AUTH_SOCK", "")

	t.Run("password", func(t *testing.T) {
		d, err := newSFTP("sftp://user:pass@" + addr + "/")
		testza.AssertNoError(t, err)
		assertSFTPWorks(t, d, dir)
	})

	t.Run("no credentials", func(t *testing.T) {
		_, err := newSFTP("sftp://user@" + addr + "/")
		testza.AssertNotNil(t, err)
	})

	t.Run("key file", func(t *testing.T) {
		writeKeyFile(t, filepath.Join(home, ".ssh", "id_ed25519"), key)
		defer os.RemoveAll(filepath.Join(home, ".ssh"))

		d, err := newSFTP("sftp://user@" + addr + "/")
		testza.AssertNoError(t, err)
		assertSFTPWorks(t, d, dir)
	})

	t.Run("agent", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// The agent is a named pipe on windows, which this test cannot serve
			return
		}

		keyring := agent.NewKeyring()
		testza.AssertNoError(t, keyring.Add(agent.AddedKey{PrivateKey: key}))
		t.Setenv("SSH_AUTH_SOCK", startAgent(t, keyring))

		d, err := newSFTP("sftp://user@" + addr + "/")
		testza.AssertNoError(t, err)
		assertSFTPWorks(t, d, dir)
	})
}

func TestDedupeSigners(t *testing.T) {
	_, a := newTestKey(t)
	_, b := newTestKey(t)
	testza.AssertEqual(t, []ssh.Signer{a, b}, dedupeSigners([]ssh.Signer{a, b, a, b, a}))
}

func assertSFTPWorks(t *testing.T, d Disk, dir string) {
	file := filepath.Join(dir, "hello.txt")
	testza.AssertNoError(t, d.Write(file, []byte("hello")))

	data, err := d.Read(file)
	testza.AssertNoError(t, err)
	testza.AssertEqual(t, "hello", string(data))
}

func newTestKey(t *testing.T) (ed25519.PrivateKey, ssh.Signer) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	testza.AssertNoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	testza.AssertNoError(t, err)
	return key, signer
}

func writeKeyFile(t *testing.T, path string, key ed25519.PrivateKey) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	testza.AssertNoError(t, err)
	testza.AssertNoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	testza.AssertNoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
}

// startAgent serves keyring on a unix socket and returns the socket path
func startAgent(t *testing.T, keyring agent.Agent) string {
	sock := filepath.Join(t.TempDir(), "agent.sock")
	listener, err := net.Listen("unix", sock)
	testza.AssertNoError(t, err)
	t.Cleanup(func() { listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keyring, conn) }()
		}
	}()

	return sock
}

// startSFTPServer serves sftp on a random localhost port, accepting user:pass and the authorized key, and returns its address
func startSFTPServer(t *testing.T, authorized ssh.PublicKey) string {
	_, hostKey := newTestKey(t)
	config := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if c.User() == "user" && string(password) == "pass" {
				return nil, nil
			}
			return nil, errors.New("wrong password")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == "user" && bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	config.AddHostKey(hostKey)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	testza.AssertNoError(t, err)
	t.Cleanup(func() { listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveSFTP(conn, config)
		}
	}()

	return listener.Addr().String()
}

func serveSFTP(conn net.Conn, config *ssh.ServerConfig) {
	sshConn, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer sshConn.Close()
	go ssh.DiscardRequests(requests)

	for newChannel := range channels {
		channel, channelRequests, err := newChannel.Accept()
		if err != nil {
			return
		}
		go func() {
			defer channel.Close()
			for req := range channelRequests {
				// The payload is an ssh string: a length prefix followed by the subsystem name
				isSFTP := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp"
				_ = req.Reply(isSFTP, nil)
				if isSFTP {
					if server, err := sftp.NewServer(channel); err == nil {
						_ = server.Serve()
					}
					return
				}
			}
		}()
	}
}
