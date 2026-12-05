package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"codefly-base/pkg/adapters"
	"codefly-base/pkg/gen"
	"codefly-base/pkg/gen/genconnect"
	"connectrpc.com/connect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"
)

// Run the generated entrypoint, not a hand-assembled Configuration: otherwise
// losing the host between endpoint resolution and the adapter goes unnoticed.
func TestListenerProcess(t *testing.T) {
	if os.Getenv("TEST_LISTENER_PROCESS") != "1" {
		return
	}
	WithConfigure(handOver)
	main()
}

// listenerFaces are the faces a listener process serves, in the order the
// endpoints are declared to it.
var listenerFaces = []string{"GRPC", "REST", "CONNECT"}

// restListener is the Configuration's supplied REST listener, set by
// main_rest_test.go. A Connect-only render has no such field, and its suite
// copies this file without that one.
var restListener func(*adapters.Configuration) *net.Listener

// handOver runs in the listener process once the entrypoint has resolved its
// endpoints, before the server binds anything. It closes the inherited
// descriptor 3 to tell the parent it got there, after writing the addresses
// it bound when TEST_LISTENER_MODE is "bind", and when the mode is "gate" it
// then waits for the parent to close descriptor 4 before the server binds.
//
// "bind" binds each face the entrypoint resolved on its resolved host and a
// port the kernel picks, and gives those listeners to the server through the
// Configuration's supplied-listener seam: the ports are held from the moment
// they are chosen. "gate" leaves the bind to the generated server.
func handOver(_ context.Context, config *adapters.Configuration) (Clean, error) {
	report := os.NewFile(3, "listener-report")
	defer report.Close()
	switch os.Getenv("TEST_LISTENER_MODE") {
	case "bind":
		listen := func(host string, face string, supplied *net.Listener) error {
			listener, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
			if err != nil {
				return err
			}
			*supplied = listener
			_, err = fmt.Fprintf(report, "%s=%s\n", face, listener.Addr())
			return err
		}
		// The rendered Connect-only main resolves no gRPC endpoint at all.
		if os.Getenv("TEST_CONNECT_ONLY") != "1" {
			if err := listen(config.EndpointGrpcHost, "GRPC", &config.GrpcListener); err != nil {
				return nil, err
			}
		}
		if config.EndpointHttpPort != nil {
			if restListener == nil {
				return nil, fmt.Errorf("REST endpoint resolved, but this render supplies no REST listener")
			}
			if err := listen(config.EndpointHttpHost, "REST", restListener(config)); err != nil {
				return nil, err
			}
		}
		if config.EndpointConnectPort != nil {
			if err := listen(config.EndpointConnectHost, "CONNECT", &config.ConnectListener); err != nil {
				return nil, err
			}
		}
	case "gate":
		report.Close()
		gate := os.NewFile(4, "listener-gate")
		defer gate.Close()
		if _, err := io.ReadAll(gate); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// TestGeneratedListenersUseOwnHosts starts the generated entrypoint as its own
// process and checks that each face listens on the host its endpoint resolved
// to: the native host alone, or every interface for a container. Then it
// reloads: a second process rebinds exactly those ports through the generated
// bind after the first stops cleanly.
//
// No port is ever chosen by one process and bound later by another. Choosing a
// free port and releasing it let any process on the machine take it first
// (codefly-dev/service-go-grpc#255), so the first process binds port 0 and
// reports what the kernel gave it. The second is started and held just before
// its bind until the first has exited, so the ports are free only between the
// first process closing them and the second binding them: the reload itself,
// the property under test, which no test can hold a port across.
//
// Every check asks the face for this process's version rather than whether a
// port accepts: a port number is only ours on the address we bound, and another
// process may hold the same number on another address or family.
func TestGeneratedListenersUseOwnHosts(t *testing.T) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var offLoopback string
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err == nil && ip.To4() != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
			offLoopback = ip.String()
			break
		}
	}
	if offLoopback == "" {
		t.Skip("non-loopback interface required to distinguish wildcard binding")
	}
	for _, tc := range []struct {
		name, runtime, host string
		wildcard            bool
	}{
		{"native-v4", "native", "127.0.0.1", false},
		{"native-v6-url-carrier", "native", "::1", false},
		{"native-localhost", "native", "localhost", false},
		{"nix", "nix", "127.0.0.1", false},
		{"container", "container", "localhost", true},
		{"kubernetes", "kubernetes", "localhost", true},
		{"legacy-absent-context", "", "localhost", true},
		{"blank-context", " ", "localhost", true},
		{"unknown-follows-core-native-default", "unknown", "127.0.0.1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Each case holds its own ports, so cases cannot take each other's.
			t.Parallel()
			start := func(mode string, bound map[string]string, gate *os.File) (stop func(), report string) {
				command := exec.Command(os.Args[0], "-test.run=^TestListenerProcess$")
				for _, env := range os.Environ() {
					if !strings.HasPrefix(env, "CODEFLY__") {
						command.Env = append(command.Env, env)
					}
				}
				command.Env = append(command.Env, "TEST_LISTENER_PROCESS=1", "TEST_LISTENER_MODE="+mode, "CODEFLY__MODULE=test", "CODEFLY__SERVICE=listener", "CODEFLY__SERVICE_VERSION=listener-proof")
				if tc.runtime != "" {
					command.Env = append(command.Env, "CODEFLY__RUNTIME_CONTEXT="+tc.runtime)
				}
				for i, api := range listenerFaces {
					// The rendered Connect-only fixture declares a nonconventional name.
					name := api
					if os.Getenv("TEST_CONNECT_ONLY") == "1" && i == 2 {
						name = "FACE2"
					}
					// Port 0 until the first process reports; a face it does
					// not serve keeps port 0 and stays unresolved.
					port := "0"
					if address, ok := bound[api]; ok {
						_, port, _ = net.SplitHostPort(address)
					}
					address := net.JoinHostPort(tc.host, port)
					// Core accepts IPv6 URL carriers; its bare IPv6 parser is a
					// separate limitation. Exercise the delivered Hostname here.
					if api != "GRPC" || tc.host == "::1" {
						address = "http://" + address
					}
					command.Env = append(command.Env, fmt.Sprintf("CODEFLY__ENDPOINT__TEST__LISTENER__%s__%s=%s", name, api, address))
				}
				read, write, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer read.Close()
				command.ExtraFiles = []*os.File{write}
				if gate != nil {
					command.ExtraFiles = append(command.ExtraFiles, gate)
				}
				log, err := os.Create(filepath.Join(t.TempDir(), "listener.log"))
				if err != nil {
					t.Fatal(err)
				}
				command.Stdout, command.Stderr = log, log
				err = command.Start()
				write.Close()
				if err != nil {
					log.Close()
					t.Fatal(err)
				}
				var once sync.Once
				stop = func() {
					once.Do(func() {
						defer log.Close()
						command.Process.Signal(syscall.SIGTERM)
						done := make(chan error, 1)
						go func() { done <- command.Wait() }()
						select {
						case err := <-done:
							if err != nil {
								t.Errorf("listener exit: %v", err)
							}
						case <-time.After(5 * time.Second):
							command.Process.Kill()
							<-done
							t.Error("listener did not stop")
						}
						if t.Failed() {
							data, _ := os.ReadFile(log.Name())
							t.Log(string(data))
						}
					})
				}
				t.Cleanup(stop)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				report, err = readUntilClosed(ctx, read)
				if err != nil {
					t.Fatalf("listener did not reach its bind: %v", err)
				}
				return stop, report
			}

			stopFirst, report := start("bind", nil, nil)
			bound := map[string]string{}
			for _, line := range strings.Fields(report) {
				face, address, _ := strings.Cut(line, "=")
				bound[face] = address
			}
			if bound["CONNECT"] == "" {
				t.Fatalf("no Connect listener reported: %q", report)
			}
			// The ports were held from the moment the kernel chose them: no
			// other socket, this test's included, can take one now.
			for face, address := range bound {
				if squatter, err := net.Listen("tcp", address); err == nil {
					squatter.Close()
					t.Fatalf("%s address %s was free to another process while the listener held it", face, address)
				}
			}
			checkListener(t, bound, offLoopback, tc.wildcard)

			// The reload: the second process waits at its bind until the
			// first has stopped and released the ports.
			gate, release, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer release.Close()
			stopSecond, _ := start("gate", bound, gate)
			gate.Close()
			stopFirst()
			release.Close()
			checkListener(t, bound, offLoopback, tc.wildcard)
			stopSecond()
		})
	}
}

// checkListener waits for the listener process at bound to answer, then
// checks that its faces are reachable off loopback exactly when they should
// listen on every interface.
func checkListener(t *testing.T, bound map[string]string, offLoopback string, wildcard bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		err := answersVersion(ctx, "CONNECT", bound["CONNECT"])
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("generated listener not ready: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if os.Getenv("TEST_CONNECT_ONLY") != "1" {
		client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: time.Second}
		defer client.CloseIdleConnections()
		response, err := client.Get("http://" + bound["REST"] + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatalf("REST self-hop health: %s", response.Status)
		}
	}
	// Probed together: an interface that drops rather than refuses a
	// connection costs each probe its whole timeout.
	var probes sync.WaitGroup
	for _, face := range listenerFaces {
		if bound[face] == "" {
			continue
		}
		_, port, _ := net.SplitHostPort(bound[face])
		probes.Go(func() {
			err := answersVersion(ctx, face, net.JoinHostPort(offLoopback, port))
			if (err == nil) != wildcard {
				t.Errorf("%s port %s off-loopback: err=%v, want wildcard=%v", face, port, err, wildcard)
			}
		})
	}
	probes.Wait()
}

// readUntilClosed reads what the listener process writes on its report
// descriptor until it closes it, which it also does by dying first.
func readUntilClosed(ctx context.Context, report *os.File) (string, error) {
	type result struct {
		data []byte
		err  error
	}
	read := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(report)
		read <- result{data, err}
	}()
	select {
	case <-ctx.Done():
		report.Close()
		return "", ctx.Err()
	case r := <-read:
		return string(r.data), r.err
	}
}

// answersVersion is nil when the face at address is this test's listener
// process: it returns the version the process was started with. Accepting a
// connection proves nothing, since any process may hold the port there.
func answersVersion(ctx context.Context, face, address string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var version string
	switch face {
	case "GRPC":
		connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return err
		}
		defer connection.Close()
		answer, err := gen.NewWebServiceClient(connection).Version(ctx, &gen.VersionRequest{})
		if err != nil {
			return err
		}
		version = answer.Version
	case "REST":
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/version", nil)
		if err != nil {
			return err
		}
		client := &http.Client{Transport: &http.Transport{Proxy: nil}}
		defer client.CloseIdleConnections()
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		var answer gen.VersionResponse
		data, err := io.ReadAll(response.Body)
		if err != nil {
			return err
		}
		if err := protojson.Unmarshal(data, &answer); err != nil {
			return fmt.Errorf("%s: %w", response.Status, err)
		}
		version = answer.Version
	case "CONNECT":
		client := &http.Client{Transport: &http.Transport{Proxy: nil}}
		defer client.CloseIdleConnections()
		answer, err := genconnect.NewWebServiceClient(client, "http://"+address).Version(ctx, connect.NewRequest(&gen.VersionRequest{}))
		if err != nil {
			return err
		}
		version = answer.Msg.Version
	}
	if version != "listener-proof" {
		return fmt.Errorf("%s at %s answered version %q", face, address, version)
	}
	return nil
}

func TestNativeListenerRefusesMissingHost(t *testing.T) {
	t.Setenv("CODEFLY__RUNTIME_CONTEXT", "native")
	defer func() {
		if recover() == nil {
			t.Fatal("missing native hostname must not become wildcard binding")
		}
	}()
	listenerHost("")
}
