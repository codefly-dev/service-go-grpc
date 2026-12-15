package main

import (
	"context"
	"encoding/json"
	"fmt"
	agentv1 "github.com/codefly-dev/core/generated/go/codefly/services/agent/v1"
	runtimev1 "github.com/codefly-dev/core/generated/go/codefly/services/runtime/v1"
	"github.com/codefly-dev/core/languages"
	"github.com/codefly-dev/core/network"
	runners "github.com/codefly-dev/core/runners/base"
	"github.com/codefly-dev/core/runners/dockerrun"
	"github.com/codefly-dev/core/shared"
	"github.com/codefly-dev/core/wool"
	"github.com/stretchr/testify/require"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"

	"github.com/codefly-dev/core/resources"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
)

func TestSetRuntimeContextNixHintUsesLocalFirst(t *testing.T) {
	ctx := context.Background()

	runtime := NewRuntime(NewService())
	runtime.Base.Runtime.RuntimeContext = resources.NewRuntimeContextNative() // start with native

	err := runtime.SetRuntimeContext(ctx, resources.NewRuntimeContextNix())
	require.NoError(t, err)
	if languages.HasGoRuntime(nil) {
		require.Equal(t, resources.RuntimeContextNative, runtime.Base.Runtime.RuntimeContext.Kind)
		require.True(t, runtime.Base.Runtime.IsNativeRuntime())
	} else if runners.CheckNixInstalled() && runners.IsNixSupported() {
		require.Equal(t, resources.RuntimeContextNix, runtime.Base.Runtime.RuntimeContext.Kind)
		require.True(t, runtime.Base.Runtime.IsNixRuntime())
	} else {
		require.Equal(t, resources.RuntimeContextContainer, runtime.Base.Runtime.RuntimeContext.Kind)
		require.True(t, runtime.Base.Runtime.IsContainerRuntime())
	}
}

func TestSetRuntimeContextNative(t *testing.T) {
	ctx := context.Background()

	runtime := NewRuntime(NewService())

	err := runtime.SetRuntimeContext(ctx, resources.NewRuntimeContextNative())
	require.NoError(t, err)

	if languages.HasGoRuntime(nil) {
		require.Equal(t, resources.RuntimeContextNative, runtime.Base.Runtime.RuntimeContext.Kind)
	} else {
		require.Equal(t, resources.RuntimeContextContainer, runtime.Base.Runtime.RuntimeContext.Kind)
	}
}

// protoCompanionMu serializes the proto-generation phase of the parallel
// create-to-run cases: the shared proto companion names its container purely
// from a millisecond timestamp, so concurrent generation risks a container
// name conflict. See its use in testCreateToRun.
var protoCompanionMu sync.Mutex

// cleanupRuntime must be registered before Init: initialization can create a
// container and then fail. Fresh contexts also let cleanup run after a test's
// request/readiness timeout, and a failed Stop must not prevent Destroy.
func cleanupRuntime(t *testing.T, runtime *Runtime) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		stop, err := runtime.Stop(ctx, &runtimev1.StopRequest{})
		cancel()
		if err != nil {
			t.Errorf("stop runtime: %v", err)
		} else if stop.GetStatus().GetState() != runtimev1.StopStatus_SUCCESS {
			t.Errorf("stop runtime: %v", stop.GetStatus())
		}

		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		destroy, err := runtime.Destroy(ctx, &runtimev1.DestroyRequest{})
		if err != nil {
			t.Errorf("destroy runtime: %v", err)
		} else if destroy.GetStatus().GetState() != runtimev1.DestroyStatus_SUCCESS {
			t.Errorf("destroy runtime: %v", destroy.GetStatus())
		}
	})
}

// These create-to-run cases each drive the full pipeline — proto companion
// codegen, a Go/Docker build of the scaffolded service, then a live boot —
// so a single case runs on the order of a minute. Run serially they overrun
// the release packaging stage's build timeout; t.Parallel lets the three
// overlap on their independent temp dirs and temporary ports so the suite's
// wall-clock is the slowest case, not their sum. The one resource they do
// share — the proto companion container — is guarded by protoCompanionMu.
func TestCreateToRunNative(t *testing.T) {
	t.Parallel()
	if languages.HasGoRuntime(nil) {
		testCreateToRun(t, resources.NewRuntimeContextNative(), false, false)
	}
}

func TestCreateToRunDocker(t *testing.T) {
	t.Parallel()
	testCreateToRun(t, resources.NewRuntimeContextContainer(), false, false)
}

func TestCreateToRunWithConnectNative(t *testing.T) {
	t.Parallel()
	// CONNECT support is now in the pinned core (the factory templates
	// reference standards.CONNECT directly), so the scaffolded service
	// resolves it — the old t.Skip is no longer warranted.
	if languages.HasGoRuntime(nil) {
		testCreateToRun(t, resources.NewRuntimeContextNative(), true, false)
	}
}

// TestCreateToRunBuiltImage holds the run that starts a service from its own
// image. The run builds the recipe and hands the image to Init; the agent must
// then serve from that image and nothing else. Without this, a container run
// that was handed an image could keep compiling the mounted source in the
// toolchain container and still answer every probe, so the difference would
// only show once the image and the checkout disagreed.
//
// It builds a real image, so it shares TestPackagingImage's opt-in.
func TestCreateToRunBuiltImage(t *testing.T) {
	if os.Getenv("CODEFLY_PACKAGING_IMAGE_TEST") != "1" {
		t.Skip("set CODEFLY_PACKAGING_IMAGE_TEST=1 for a real Docker build")
	}
	t.Parallel()
	testCreateToRun(t, resources.NewRuntimeContextContainer(), false, true)
}

// buildServiceImage builds the recipe the Builder emits for the scaffolded
// service, as the CLI does for a local run, and returns the reference the CLI
// would hand to Init: the repository and the digest of what the engine loaded.
func buildServiceImage(t *testing.T, builder *Builder, identity *basev1.ServiceIdentity) string {
	t.Helper()
	root := filepath.Join(identity.GetWorkspacePath(), identity.GetRelativeToWorkspace())
	response, err := builder.Build(t.Context(), &builderv1.BuildRequest{
		OutputDirectory: filepath.Join(root, "builder"),
		BuildContext: &builderv1.BuildContext{Kind: &builderv1.BuildContext_DockerBuildContext{
			DockerBuildContext: &builderv1.DockerBuildContext{DockerRepository: "registry.example.com"},
		}},
	})
	require.NoError(t, err)
	require.Equal(t, builderv1.BuildStatus_SUCCESS, response.GetState().GetState(), response.GetState().GetMessage())
	plan := response.GetResult().GetDockerBuildPlan()
	require.Len(t, plan.GetRecipes(), 1)

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	docker := func(args ...string) string {
		t.Helper()
		output, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		require.NoError(t, err, "%s", output)
		return strings.TrimSpace(string(output))
	}
	image := fmt.Sprintf("codefly-built-image-test:%d", time.Now().UnixNano())
	arch := docker("version", "--format", "{{.Server.Arch}}")
	docker("build", "--progress=plain", "--platform", "linux/"+arch, "--build-arg", "TARGETARCH="+arch,
		"-t", image, "-f", filepath.Join(root, "builder", plan.GetRecipes()[0].GetDockerfile()), root)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		output, err := exec.CommandContext(cleanup, "docker", "image", "rm", image).CombinedOutput()
		require.NoError(t, err, "%s", output)
	})
	// The handoff names the image by content. An engine that keeps no
	// repository digest for an image it built itself cannot express it, and
	// the CLI refuses the handoff there too.
	built := docker("image", "inspect", "--format", "{{join .RepoDigests \"\\n\"}}", image)
	if built == "" {
		t.Skip("this container engine exposes no repository digest for a locally built image (it needs the containerd image store)")
	}
	return strings.Split(built, "\n")[0]
}

func testCreateToRun(t *testing.T, runtimeContext *basev1.RuntimeContext, withConnect, builtImage bool) {
	wool.SetGlobalLogLevel(wool.DEBUG)
	ctx := context.Background()

	var err error
	tmpDir := t.TempDir()

	workspace := &resources.Workspace{Name: "test"}

	// The workspace has to exist ON DISK, not only in this test. A service
	// running locally resolves its own address through the workspace found above
	// it; only a DEPLOYED process resolves from the injected carriers (sdk-go
	// for.go: no workspace and not deployed is ErrNoDeclaredEndpoints). This
	// fixture used to keep the workspace in memory alone, so the scaffolded
	// service found none, could not resolve the address it was told to listen
	// on, and the only symptom was a port that never accepted a connection.
	//
	// layout: modules, with an explicit path -- a flat workspace IS one module
	// named after itself and carries no list of others.
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, resources.WorkspaceConfigurationName),
		[]byte("name: test\nlayout: modules\nmodules:\n    - name: mod\n      path: mod\n"), 0o600))

	service := &resources.Service{Name: "svc", Version: "0.0.0"}
	err = service.SaveAtDir(ctx, path.Join(tmpDir, fmt.Sprintf("mod/services/%s", service.Name)))
	require.NoError(t, err)
	service.WithModule("mod")
	mod := &resources.Module{Name: "mod"}

	err = mod.SaveToDir(ctx, path.Join(tmpDir, "mod"))
	require.NoError(t, err)

	// The module has to DECLARE the service, for the same reason the workspace
	// declares the module: resolution reads manifests, it does not scan
	// directories, so a service saved beside an empty module manifest is one
	// LoadServiceFromName cannot find ("resource <svc> of type <service> not
	// found").
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "mod", resources.ModuleConfigurationName),
		[]byte("name: mod\nservices:\n    - name: svc\n      path: svc\n"), 0o600))

	identity := &basev1.ServiceIdentity{
		Name:                service.Name,
		Version:             service.Version,
		Module:              "mod",
		Workspace:           workspace.Name,
		WorkspacePath:       tmpDir,
		RelativeToWorkspace: fmt.Sprintf("mod/services/%s", service.Name),
	}
	env := resources.LocalEnvironment()

	// randomize
	env.NamingScope = strconv.Itoa(time.Now().Second())

	builder := NewBuilder(NewService())

	creationMode := &builderv1.CreationMode{Communicate: withConnect}
	resp, err := builder.Load(ctx, &builderv1.LoadRequest{Identity: identity, CreationMode: creationMode})
	require.NoError(t, err)
	require.NotNil(t, resp)
	if withConnect {
		confirm := func(value bool) *agentv1.Answer {
			return &agentv1.Answer{Value: &agentv1.Answer_Confirm{Confirm: &agentv1.ConfirmAnswer{Confirmed: value}}}
		}
		builder.answers = map[string]*agentv1.Answer{
			HotReload:                 confirm(true),
			DebugSymbols:              confirm(false),
			RaceConditionDetectionRun: confirm(false),
			RestEndpointSetting:       confirm(true),
			ConnectEndpointSetting:    confirm(true),
		}
	}

	// Proto generation runs the shared proto companion, whose Docker container
	// is named proto-<unix-milli> with no per-service component (core
	// companions/proto). Two of these parallel cases generating in the same
	// millisecond would request the same container name and one would fail with
	// a name conflict, so serialize just the generation phase; the dominant
	// build-and-run phase below still overlaps across cases.
	func() {
		protoCompanionMu.Lock()
		defer protoCompanionMu.Unlock()

		createResponse, err := builder.Create(ctx, &builderv1.CreateRequest{})
		require.NoError(t, err)
		require.Equal(
			t,
			builderv1.CreateStatus_CREATED,
			createResponse.GetState().GetState(),
			createResponse.GetState().GetMessage(),
		)
		// The scaffolded server registers grpc.health.v1.Health, so the
		// service it creates must say so — that declaration is what turns the
		// rendered Kubernetes probes from transport-only into semantic ones.
		require.Equal(t, HealthModeGrpc, builder.GoGrpc.Settings.Health.Mode)
		spec, err := os.ReadFile(path.Join(tmpDir, "mod", "services", service.Name, "service.codefly.yaml"))
		require.NoError(t, err)
		require.Contains(t, string(spec), "mode: grpc")

		syncResponse, err := builder.Sync(ctx, &builderv1.SyncRequest{DryRun: true})
		require.NoError(t, err)
		require.Equal(t, builderv1.SyncStatus_SUCCESS, syncResponse.GetState().GetState(), syncResponse.GetState().GetMessage())
		require.Empty(t, syncResponse.GetChangedFiles(), "a newly created service must already be sync-clean")
	}()

	runtimeImage := ""
	if builtImage {
		runtimeImage = buildServiceImage(t, builder, identity)
	}

	// Now run it
	runtime := NewRuntime(NewService())

	_, err = runtime.Load(ctx, &runtimev1.LoadRequest{
		Identity:     identity,
		Environment:  shared.Must(env.Proto()),
		DisableCatch: true})
	require.NoError(t, err)

	expectedEndpoints := 2 // grpc + rest
	if withConnect {
		expectedEndpoints = 3 // grpc + rest + connect
	}
	require.Equal(t, expectedEndpoints, len(runtime.Endpoints))

	// Create temporary network mappings
	networkManager, err := network.NewRuntimeManager(ctx, nil)
	require.NoError(t, err)
	networkManager.WithTemporaryPorts()

	networkMappings, err := networkManager.GenerateNetworkMappings(ctx, env, workspace, runtime.Identity, runtime.Endpoints, runtimeContext)
	require.NoError(t, err)
	require.NotNil(t, networkMappings)
	require.Equal(t, expectedEndpoints, len(networkMappings))

	cleanupRuntime(t, runtime)
	init, err := runtime.Init(ctx, &runtimev1.InitRequest{
		RuntimeImage:            runtimeImage,
		RuntimeContext:          runtimeContext,
		ProposedNetworkMappings: networkMappings})
	require.NoError(t, err)
	require.NotNil(t, init)
	require.Equal(t, runtimev1.InitStatus_READY, init.GetStatus().GetState(), init.GetStatus().GetMessage())

	testRun(t, runtime, ctx, identity, networkMappings)

	if builtImage {
		requireServedByBuiltImage(t, runtime, runtimeImage)
	}

	// Test Connect endpoint (if configured)
	testConnectEndpoint(t, runtime, ctx, identity, networkMappings)

	// Test
	test, err := runtime.Test(ctx, &runtimev1.TestRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.TestRunResult_PASSED, test.GetResult().GetState(), test.GetResult().GetMessage())

}

// requireServedByBuiltImage proves what answered testRun: the container the
// agent started runs the image it was handed, the agent compiled nothing, and
// that container's death is the service's.
func requireServedByBuiltImage(t *testing.T, runtime *Runtime, image string) {
	t.Helper()
	require.NotNil(t, runtime.builtContainer, "no container was started from the built image")
	id, err := runtime.builtContainer.ContainerID()
	require.NoError(t, err)
	inspect := func(format string) string {
		output, err := exec.CommandContext(t.Context(), "docker", "container", "inspect", "--format", format, id).CombinedOutput()
		require.NoError(t, err, "%s", output)
		return strings.TrimSpace(string(output))
	}
	want, err := dockerrun.ParseRuntimeImage(image)
	require.NoError(t, err)
	require.Equal(t, want.FullName(), inspect("{{.Config.Image}}"))
	require.Equal(t, "[]", inspect("{{.Mounts}}"), "a built image serves from its own files; no source is mounted")
	_, compiled := runtime.RunnerEnvironment.HostExecutable()
	require.False(t, compiled, "the agent compiled the source although it was handed an image")

	// The service is that container. Killing it behind the agent's back must
	// revoke readiness, as an unexpected exit of the native binary does.
	output, err := exec.CommandContext(t.Context(), "docker", "kill", id).CombinedOutput()
	require.NoError(t, err, "%s", output)
	requireEventualStatus(t, runtime, runtimev1.StartStatus_ERROR)
}

func testRun(t *testing.T, runtime *Runtime, ctx context.Context, identity *basev1.ServiceIdentity, networkMappings []*basev1.NetworkMapping) {

	instance, err := resources.FindNetworkInstanceInNetworkMappings(ctx, networkMappings, runtime.GoGrpc.RestEndpoint, resources.NewNativeNetworkAccess())
	require.NoError(t, err)

	_, err = runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)

	const readinessTimeout = 30 * time.Second
	const readinessPollInterval = 200 * time.Millisecond
	client := http.Client{Timeout: time.Second}
	deadline := time.Now().Add(readinessTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		response, err := client.Get(fmt.Sprintf("%s/version", instance.Address))
		if err != nil {
			lastErr = err
			time.Sleep(readinessPollInterval)
			continue
		}
		if response.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("version endpoint returned %s", response.Status)
			response.Body.Close()
			time.Sleep(readinessPollInterval)
			continue
		}

		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		require.NoError(t, err)

		var data map[string]interface{}
		err = json.Unmarshal(body, &data)
		require.NoError(t, err)

		version, ok := data["version"].(string)
		require.True(t, ok)
		require.Equal(t, identity.Version, version)

		// The gateway proxies grpc.health.v1 as /healthz
		healthResponse, err := client.Get(fmt.Sprintf("%s/healthz", instance.Address))
		if err != nil {
			lastErr = err
			time.Sleep(readinessPollInterval)
			continue
		}
		healthResponse.Body.Close()
		if healthResponse.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("health endpoint returned %s", healthResponse.Status)
			time.Sleep(readinessPollInterval)
			continue
		}
		return
	}
	t.Fatalf("REST endpoint %s was not ready within %s: %v", instance.Address, readinessTimeout, lastErr)
}

func testConnectEndpoint(t *testing.T, runtime *Runtime, ctx context.Context, identity *basev1.ServiceIdentity, networkMappings []*basev1.NetworkMapping) {
	if runtime.GoGrpc.ConnectEndpoint == nil {
		t.Log("no connect endpoint configured, skipping connect test")
		return
	}

	instance, err := resources.FindNetworkInstanceInNetworkMappings(ctx, networkMappings, runtime.GoGrpc.ConnectEndpoint, resources.NewNativeNetworkAccess())
	require.NoError(t, err)

	// Connect protocol uses POST with JSON body to the generated service path.
	client := http.Client{Timeout: 2 * time.Second}
	baseURL := instance.Address
	if !strings.Contains(baseURL, "://") {
		baseURL = "http://" + baseURL
	}
	const readinessTimeout = 30 * time.Second
	const readinessPollInterval = 200 * time.Millisecond
	deadline := time.Now().Add(readinessTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		procedure := fmt.Sprintf("/api.v1.%sService/Version", shared.ToTitle(identity.Name))
		req, err := http.NewRequest("POST", baseURL+procedure, strings.NewReader("{}"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")

		response, err := client.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(readinessPollInterval)
			continue
		}
		if response.StatusCode != http.StatusOK {
			body, readErr := io.ReadAll(response.Body)
			response.Body.Close()
			if readErr != nil {
				lastErr = fmt.Errorf("Connect endpoint returned %s and its body could not be read: %w", response.Status, readErr)
			} else {
				lastErr = fmt.Errorf("Connect endpoint returned %s: %s", response.Status, strings.TrimSpace(string(body)))
			}
			time.Sleep(readinessPollInterval)
			continue
		}

		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		require.NoError(t, err)

		var data map[string]interface{}
		err = json.Unmarshal(body, &data)
		require.NoError(t, err)

		version, ok := data["version"].(string)
		require.True(t, ok)
		require.Equal(t, identity.Version, version)
		t.Log("Connect endpoint working:", version)
		return
	}
	t.Fatalf("Connect endpoint %s was not ready within %s: %v", baseURL, readinessTimeout, lastErr)
}

func testNoApi(t *testing.T, runtime *Runtime, ctx context.Context, networkMappings []*basev1.NetworkMapping) {
	instance, err := resources.FindNetworkInstanceInNetworkMappings(ctx, networkMappings, runtime.GoGrpc.RestEndpoint, resources.NewNativeNetworkAccess())
	require.NoError(t, err)

	client := http.Client{Timeout: 200 * time.Millisecond}
	// HTTP
	response, err := client.Get(fmt.Sprintf("%s/version", instance.Address))
	if err != nil {
		return
	}

	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)

	fmt.Println(string(body))

	t.Fatal("should not have reached here")

}
