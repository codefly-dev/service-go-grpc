package main

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	runtimev1 "github.com/codefly-dev/core/generated/go/codefly/services/runtime/v1"
	"github.com/codefly-dev/core/languages"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/runners/dockerrun"
	"github.com/stretchr/testify/require"
)

const suppliedImage = "codefly-local/runtime@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// The CLI builds no image for a service whose manifest names one, and leaves
// that value's validation to the agent (runtime-init-image/v1). So the agent is
// the only place a manifest image is read: ignoring it made a container run
// fall back to compiling the checkout, even for a manifest pinned to `latest`.
// The manifest wins over the run's image, and an invalid one is refused even
// beside a valid supplied image and even on a run that starts no image.
func TestInitSelectsTheImageTheManifestNamesOverTheOneTheRunBuilt(t *testing.T) {
	if !languages.HasGoRuntime(nil) {
		t.Skip("native go toolchain not available")
	}
	for _, tc := range []struct {
		name      string
		container bool
		manifest  string
		supplied  string
		refusal   string
		want      string
		local     bool
	}{
		{name: "the run's image, when the manifest names none", container: true, supplied: suppliedImage, want: suppliedImage, local: true},
		{name: "a valid manifest image", container: true, manifest: "registry.example.com/team/svc:1.2.3", want: "registry.example.com/team/svc:1.2.3"},
		{name: "the manifest over the run's image", container: true, manifest: "registry.example.com/team/svc:1.2.3", supplied: suppliedImage, want: "registry.example.com/team/svc:1.2.3"},
		{name: "a manifest on latest, beside a valid run image", container: true, manifest: "team/svc:latest", supplied: suppliedImage, refusal: "latest"},
		{name: "a malformed manifest", container: true, manifest: "Not A Reference", refusal: "invalid runtime image"},
		{name: "an unpinned manifest", container: true, manifest: "team/svc", refusal: "tag or a sha256 digest"},
		{name: "an invalid manifest on a native run", manifest: "team/svc:latest", refusal: "latest"},
		{name: "an invalid image from the run", container: true, supplied: "team/svc", refusal: "this run supplied"},
		{name: "a native run starts no image", manifest: "registry.example.com/team/svc:1.2.3", supplied: suppliedImage},
		{name: "no image named", container: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtimeContext := resources.NewRuntimeContextNative()
			if tc.container {
				runtimeContext = resources.NewRuntimeContextContainer()
			}
			runtime, mappings, _ := loadNamedEndpointRuntime(t, runtimeContext)
			runtime.GoGrpc.Settings.ServiceImage = tc.manifest
			if tc.want == "" && tc.container && tc.refusal == "" {
				// No image at all is the toolchain container run; selection is
				// what is under test, so stop before one is created.
				image, fromManifest, err := dockerrun.SelectRuntimeImage(tc.manifest, tc.supplied)
				require.NoError(t, err)
				require.Nil(t, image)
				require.False(t, fromManifest)
				return
			}

			init, err := runtime.Init(context.Background(), &runtimev1.InitRequest{
				RuntimeImage:            tc.supplied,
				RuntimeContext:          runtimeContext,
				ProposedNetworkMappings: mappings,
			})
			require.NoError(t, err)
			if tc.refusal != "" {
				require.Equal(t, runtimev1.InitStatus_ERROR, init.GetStatus().GetState())
				require.Contains(t, init.GetStatus().GetMessage(), tc.refusal)
				require.Nil(t, runtime.builtImage)
				return
			}
			require.Equal(t, runtimev1.InitStatus_READY, init.GetStatus().GetState(), init.GetStatus().GetMessage())
			if tc.want == "" {
				require.Nil(t, runtime.builtImage)
				return
			}
			require.Equal(t, tc.want, runtime.builtImage.FullName())
			require.Equal(t, tc.local, runtime.builtImageLocal, "only the run's own build is promised to be in the engine")
		})
	}
}

func initForImage(t *testing.T, supplied string) *Runtime {
	t.Helper()
	runtimeContext := resources.NewRuntimeContextContainer()
	runtime, mappings, _ := loadNamedEndpointRuntime(t, runtimeContext)
	init, err := runtime.Init(context.Background(), &runtimev1.InitRequest{
		RuntimeImage:            supplied,
		RuntimeContext:          runtimeContext,
		ProposedNetworkMappings: mappings,
	})
	require.NoError(t, err)
	require.Equal(t, runtimev1.InitStatus_READY, init.GetStatus().GetState(), init.GetStatus().GetMessage())
	return runtime
}

// The image the run built is named by digest, which says what it is and not
// that this engine still has it. Missing, it must fail the start: resolving it
// would send the reference to a registry and start whatever came back.
func TestStartNeverPullsTheImageTheRunBuilt(t *testing.T) {
	if !languages.HasGoRuntime(nil) {
		t.Skip("native go toolchain not available")
	}
	runtime := initForImage(t, suppliedImage)
	cleanupRuntime(t, runtime)

	start, err := runtime.Start(context.Background(), &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_ERROR, start.GetStatus().GetState())
	require.Contains(t, start.GetStatus().GetMessage(), "never pulled")
}

// A container already under this service's image name may be someone else's.
// Start refuses to adopt it, and then nothing this runtime does to clean up
// after itself — the failed Start, Stop, Destroy — may remove it: it held the
// name, never the container.
func TestAFailedImageStartLeavesAnotherOwnersContainerAlone(t *testing.T) {
	if !languages.HasGoRuntime(nil) {
		t.Skip("native go toolchain not available")
	}
	ctx := context.Background()
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
		return strings.TrimSpace(string(out))
	}
	docker("pull", "--quiet", "alpine:3.19.1")
	local := docker("image", "inspect", "--format", "{{index .RepoDigests 0}}", "alpine:3.19.1")

	runtime := initForImage(t, local)
	name := dockerrun.ServiceImageContainerName(runtime.UniqueWithWorkspace())
	foreign := docker("create", "--name", name,
		"--label", dockerrun.LabelCodeflyOwner+"=true",
		"--label", dockerrun.LabelCodeflyName+"="+name,
		"--label", dockerrun.LabelCodeflyService+"=other/service",
		local, "sleep", "300")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", foreign).Run() })

	start, err := runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_ERROR, start.GetStatus().GetState())
	require.Contains(t, start.GetStatus().GetMessage(), "another or unbound parent service")

	stop, err := runtime.Stop(ctx, &runtimev1.StopRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StopStatus_SUCCESS, stop.GetStatus().GetState(), stop.GetStatus().GetMessage())
	destroy, err := runtime.Destroy(ctx, &runtimev1.DestroyRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.DestroyStatus_SUCCESS, destroy.GetStatus().GetState(), destroy.GetStatus().GetMessage())

	require.Equal(t, foreign, docker("container", "inspect", "--format", "{{.Id}}", name),
		"cleanup after a refused start removed another owner's container")
}
