package service

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/stretchr/testify/require"
)

func TestEmailIMAPConnectionLifecycle(t *testing.T) {
	// Reuse the loopback test certificate with normal TLS verification.
	fixture := httptest.NewTLSServer(nil)
	defer fixture.Close()
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	config := &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"}
	for _, stage := range []string{"greeting timeout", "login timeout", "cancel greeting", "cancel login", "rejected", "cancel logout", "success", "SELECT", "SEARCH", "FETCH", "STORE", "local processing"} {
		t.Run(stage, func(t *testing.T) {
			ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: fixture.TLS.Certificates})
			require.NoError(t, err)
			defer ln.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg := EmailRuntimeConfig{IMAPHost: "127.0.0.1", IMAPPort: ln.Addr().(*net.TCPAddr).Port, Address: "user@example.com", Password: "fixture"}
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
				if err := conn.(*tls.Conn).Handshake(); err != nil {
					return
				}
				stall := func() {
					if strings.HasPrefix(stage, "cancel") {
						cancel()
					}
					_, _ = io.Copy(io.Discard, conn)
				}
				if strings.Contains(stage, "greeting") {
					stall()
					return
				}
				fmt.Fprint(conn, "* OK [CAPABILITY IMAP4rev1] ready\r\n")
				scan := bufio.NewScanner(conn)
				for scan.Scan() {
					fields := strings.Fields(scan.Text())
					command := fields[1]
					if command == "UID" {
						command = fields[2]
					}
					if command == stage {
						stall()
						return
					}
					switch command {
					case "SELECT", "FETCH", "STORE":
						fmt.Fprintf(conn, "%s OK complete\r\n", fields[0])
					case "LOGIN":
						if strings.Contains(stage, "login") {
							stall()
							return
						}
						if stage == "rejected" {
							fmt.Fprintf(conn, "%s NO invalid credentials\r\n", fields[0])
							stall()
							return
						}
						fmt.Fprintf(conn, "%s OK login complete\r\n", fields[0])
					case "LOGOUT":
						if stage == "cancel logout" {
							stall()
							return
						}
						fmt.Fprintf(conn, "* BYE goodbye\r\n%s OK logout complete\r\n", fields[0])
						return
					default:
						fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1\r\n%s OK capability\r\n", fields[0])
					}
				}
			}()
			connectLimit, loginLimit := emailIMAPTimeout, emailIMAPTimeout
			if stage == "greeting timeout" {
				connectLimit = 300 * time.Millisecond
			}
			if stage == "login timeout" {
				loginLimit = 100 * time.Millisecond
			}
			started := time.Now()
			client, err := connectEmailIMAP(ctx, cfg, config, connectLimit, loginLimit)
			switch stage {
			case "SELECT", "SEARCH", "FETCH", "STORE", "local processing":
				require.NoError(t, err)
				session := client.(*emailIMAPSession)
				require.Equal(t, 30*time.Second, session.Timeout)
				session.Timeout = 100 * time.Millisecond
				_, err = client.Select("INBOX", false)
				if stage != "SELECT" {
					require.NoError(t, err)
					switch stage {
					case "SEARCH":
						_, err = client.UidSearch(unseenCriteria())
					case "FETCH":
						_, err = fetchEmailMessageMetadata(client, []uint32{1})
					case "STORE", "local processing":
						if stage == "local processing" {
							_, err = fetchEmailMessageMetadata(client, []uint32{1})
							require.NoError(t, err)
							time.Sleep(2 * session.Timeout)
						}
						err = storeSeen(client, []uint32{1})
					}
				}
				logoutEmailIMAP(ctx, client)
				if stage == "local processing" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			case "success", "cancel logout":
				require.NoError(t, err)
				logoutEmailIMAP(ctx, client)
				require.Equal(t, stage == "cancel logout", ctx.Err() != nil)
			case "rejected":
				require.ErrorIs(t, err, channel.ErrAuthentication)
			case "cancel greeting", "cancel login":
				require.ErrorIs(t, err, context.Canceled)
			default:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
			<-done
			require.Less(t, time.Since(started), 2*time.Second)
		})
	}
}
