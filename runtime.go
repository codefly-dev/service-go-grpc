package main

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/codefly-dev/core/agents/helpers/code"
	"github.com/codefly-dev/core/agents/services"
	"github.com/codefly-dev/core/builders"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	runtimev1 "github.com/codefly-dev/core/generated/go/codefly/services/runtime/v1"
	"github.com/codefly-dev/core/llmout"
	"github.com/codefly-dev/core/resources"
	runners "github.com/codefly-dev/core/runners/base"
	"github.com/codefly-dev/core/runners/dockerrun"
	golanghelpers "github.com/codefly-dev/core/runners/golang"
	"github.com/codefly-dev/core/shared"
	"github.com/codefly-dev/core/wool"

	goruntime "github.com/codefly-dev/service-go/pkg/runtime"
)

// Runtime is the gRPC specialization of the generic Go Runtime.
//
// Embedding chain:
//
//	*goruntime.Runtime  — promotes Test, Lint, Build, Information,
//	                      and services.Base (Wool, Logger, Location,
//	                      Identity, EnvironmentVariables, NetworkMappings,
//	                      Endpoints, Watcher, Events, SetupWatcher, …)
//	                      via *goservice.Service.
//	GoGrpc *Service     — go-grpc-specific state: richer Settings and
//	                      the three protocol endpoints.
//
// Inherited methods: Test, Lint, Build, Information — the generic
// uv-equivalent implementations already do exactly what go-grpc needs.
//
// Overridden methods: Load, SetRuntimeContext, CreateRunnerEnvironment,
// Init, Start, Stop, Destroy — go-grpc adds gRPC/REST/Connect endpoint
// wiring, multi-port container binding, and agent command registration.
type Runtime struct {
	*goruntime.Runtime

	// GoGrpc is the go-grpc-layer service state. Access gRPC-specific
	// endpoints and the richer Settings via s.GoGrpc.*.
	GoGrpc *Service

	cacheLocation string
	runner        runners.Proc
	// builtImage is the image a container run starts this service from
	// (runtime-init-image/v1): the one the manifest names (`runtime-image`), else
	// the one the run built from this service's own recipe and handed to Init.
	// When it is set, Start runs that image — the artifact a deployment would
	// run — instead of compiling the source, and builtContainer is its
	// container while one is serving. builtImageLocal is set for the run's own
	// build, which is in the engine already and is never pulled.
	builtImage      *resources.DockerImage
	builtImageLocal bool
	builtContainer  *dockerrun.DockerEnvironment

	// toolchainMu serializes ensureToolchain: Init, Test, Lint and Build each
	// run on their own gRPC goroutine. toolchainReady is cleared by Init, which
	// re-initializes the environment as it always has.
	toolchainMu    sync.Mutex
	toolchainReady bool
	// runnerCancel cancels the context the current runner's supervise
	// goroutine waits on. We cancel it BEFORE any intentional stop (a
	// hot-reload rebuild-replace or an explicit Stop) so the goroutine can
	// tell a deliberate teardown from a real crash — otherwise every stop is
	// misreported as "exited unexpectedly" and tears the whole tree down,
	// aborting the rebuild. nil before the first Start.
	runnerCancel context.CancelFunc
	testProc     runners.Proc

	// startMu gives a start attempt exclusive ownership of runner,
	// runnerCancel and the generation sequence for its whole duration. gRPC
	// dispatches every RPC on its own goroutine and nothing upstream promises
	// Start is called once at a time. Stop and Destroy hold it too: they mutate
	// the same fields, and a teardown that interleaved would be overwritten by
	// the attempt's STARTED — together with the artifact it reported, which a
	// consumer would then approve as the build of a process that was killed.
	startMu sync.Mutex

	// lifecycle orders the STARTED commit against the exit report of the
	// runner it commits — the pair whose interleaving decides whether a dead
	// binary is reported as running. It does NOT cover the StartError paths,
	// which reach StartStatus through the wrapper's own lock alone.
	lifecycle sync.Mutex
	// generation counts start attempts. A runner only speaks for the service
	// while its generation is the current one: once a rebuild-replace has
	// begun, the previous binary's exit says nothing about what is serving.
	generation uint64

	// buildLog collects the output of the toolchain commands the runner
	// environment runs. See bindRunnerEnvironment for why it is installed
	// once rather than swapped around each build.
	buildLog buildLog
}

// buildLog is the sink installed on the runner environment. Writes arrive
// from whichever gRPC goroutine is running a toolchain command, so it carries
// its own lock.
type buildLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *buildLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *buildLog) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *buildLog) snapshot() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// NewRuntime composes a go-grpc Runtime by constructing a generic
// goruntime.Runtime bound to the same Service and wiring the go-grpc
// outer.
func NewRuntime(svc *Service) *Runtime {
	return &Runtime{
		Runtime: goruntime.New(svc.Service),
		GoGrpc:  svc,
	}
}

func (s *Runtime) Load(ctx context.Context, req *runtimev1.LoadRequest) (*runtimev1.LoadResponse, error) {

	// Pass the go-grpc Settings (which inline-embeds goservice.Settings,
	// so the generic fields are populated via pointer-sharing in NewService)
	// rather than the promoted generic Settings pointer — otherwise
	// rest-endpoint / connect-endpoint are dropped during YAML unmarshal.
	err := s.Base.Load(ctx, req.Identity, s.GoGrpc.Settings)
	if err != nil {
		return s.Base.Runtime.LoadErrorf(err, "loading base")
	}

	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	if req.DisableCatch {
		s.Wool.DisableCatch()
	}
	if err = s.Settings.Validate(); err != nil {
		return s.Base.Runtime.LoadErrorf(err, "invalid Go settings")
	}

	s.Base.Runtime.SetEnvironment(req.Environment)

	s.Service.SourceLocation, err = s.LocalDirCreate(ctx, "%s", s.Settings.GoSourceDir())
	if err != nil {
		return s.Base.Runtime.LoadErrorf(err, "creating source location")
	}

	s.cacheLocation, err = s.LocalDirCreate(ctx, ".cache")
	if err != nil {
		return s.Base.Runtime.LoadErrorf(err, "creating cache location")
	}

	if s.Watcher != nil {
		s.Watcher.Pause()
	}

	s.Endpoints, err = s.Base.Service.LoadEndpoints(ctx)
	if err != nil {
		return s.Base.Runtime.LoadErrorf(err, "loading endpoints")
	}

	if err := s.GoGrpc.discoverEndpoints(ctx); err != nil {
		return s.Base.Runtime.LoadErrorf(err, "discovering RPC endpoints")
	}

	// Register agent commands
	s.registerCommands()

	return s.Base.Runtime.LoadResponse()
}

func (s *Runtime) SetRuntimeContext(_ context.Context, runtimeContext *basev1.RuntimeContext) error {
	s.Base.Runtime.RuntimeContext = golanghelpers.SetGoRuntimeContext(runtimeContext)
	return nil
}

func (s *Runtime) CreateRunnerEnvironment(ctx context.Context) error {
	s.Wool.Trace("creating runner environment in", wool.DirField(s.Identity.WorkspacePath))

	// Resolve the runtime image: settings override takes priority, else
	// fall back to the codefly-built default. Override rejects :latest to
	// keep builds reproducible.
	image := goruntime.RuntimeImage
	if override := s.GoGrpc.Settings.RuntimeImage; override != "" {
		parsed, perr := resources.ParsePinnedImage(override)
		if perr != nil {
			return s.Wool.Wrapf(perr, "invalid docker-image override in service.codefly.yaml")
		}
		s.Wool.Info("using docker-image override (not recommended)", wool.Field("image", parsed.FullName()))
		image = parsed
	}

	cfg := golanghelpers.RunnerConfig{
		RuntimeImage:   image,
		WorkspacePath:  s.Identity.WorkspacePath,
		RelativeSource: s.Identity.RelativeToWorkspace,
		UniqueName:     s.UniqueWithWorkspace(),
		CacheLocation:  s.cacheLocation,
		Settings:       &s.Settings.GoAgentSettings,
	}

	// A service started from its built image does not compile in this
	// environment: it only serves Test, Lint, Build and the tooling commands.
	// So it takes the backend a host-based run would, and binds no port — the
	// image's container owns them.
	toolchain := s.Base.Runtime.RuntimeContext
	if s.builtImage != nil {
		toolchain = golanghelpers.SetGoRuntimeContext(resources.NewRuntimeContextFree())
	}

	env, err := golanghelpers.CreateRunner(ctx, toolchain, cfg)
	if err != nil {
		return err
	}

	// Bind endpoint ports for container runtime (agent-specific).
	if s.Base.Runtime.IsContainerRuntime() && s.builtImage == nil {
		for _, endpoint := range s.Endpoints {
			instance, err := resources.FindNetworkInstanceInNetworkMappings(ctx, s.NetworkMappings, endpoint, resources.NewContainerNetworkAccess())
			if err != nil {
				return s.Wool.Wrapf(err, "cannot find %s network instance for endpoint %q", endpoint.Api, endpoint.Name)
			}
			env.WithPort(ctx, instance.Port)
		}
	}

	// The service's environment is not put on the runner environment: Start
	// hands the process the complete set, and a process inherits the runner
	// environment's entries beneath its own. Adding the set here as well
	// delivered every configuration variable twice, and a core that counts
	// each entry (before v0.19.12) refused a service at half the limit.
	s.bindRunnerEnvironment(env)
	// Share the underlying RunnerEnvironment with Code / Tooling / commands
	// so goimports / gofmt / go get / buf generate / go mod tidy all run in
	// the plugin's configured mode. Mirrors what the generic go runtime does.
	s.GoGrpc.Service.ActiveEnv = env.Env()
	return nil
}

func (s *Runtime) Init(ctx context.Context, req *runtimev1.InitRequest) (*runtimev1.InitResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	s.Base.Runtime.LogInitRequest(req)

	err := s.SetRuntimeContext(ctx, req.RuntimeContext)
	if err != nil {
		return s.Base.Runtime.InitErrorf(err, "cannot set runtime context")
	}

	// The image this run starts the service from. The manifest's choice wins
	// over the one the run built, and is validated whatever the context: a
	// valid supplied image must not hide a manifest pinned to `latest`, nor a
	// native run a manifest the next container run would refuse. Only a
	// container run starts an image.
	image, fromManifest, err := dockerrun.SelectRuntimeImage(s.GoGrpc.Settings.ServiceImage, req.GetRuntimeImage())
	if err != nil {
		return s.Base.Runtime.InitErrorf(err, "cannot select the image to run")
	}
	s.builtImage, s.builtImageLocal = nil, false
	if image != nil && s.Base.Runtime.IsContainerRuntime() {
		s.builtImage, s.builtImageLocal = image, !fromManifest
		s.Wool.Forwardf("this run starts the image %s", s.builtImage.FullName())
	}

	s.Wool.Forwardf("starting execution environment in %s mode", s.Base.Runtime.RuntimeContext.Kind)

	s.EnvironmentVariables.SetRuntimeContext(s.Base.Runtime.RuntimeContext)

	s.NetworkMappings = req.ProposedNetworkMappings

	// Service's own configuration: configurations/<env>/*.env (incl. *.secret.env)
	// → the service's own configured values injected into its environment. Without
	// this a service never receives its own config (e.g. secrets via
	// CODEFLY__SERVICE_SECRET_CONFIGURATION__...). Mirror python-fastapi.
	err = s.EnvironmentVariables.AddConfigurations(ctx, req.Configuration)
	if err != nil {
		return s.Base.Runtime.InitError(err)
	}

	// Project configurations
	err = s.EnvironmentVariables.AddConfigurations(ctx, req.WorkspaceConfigurations...)
	if err != nil {
		return s.Base.Runtime.InitError(err)
	}

	// Filter resources for the scope
	confs := resources.FilterConfigurations(req.DependenciesConfigurations, s.Base.Runtime.RuntimeContext)

	s.Wool.Trace("adding configurations", wool.Field("configurations", resources.MakeManyConfigurationSummary(confs)))
	if err = s.EnvironmentVariables.AddConfigurations(ctx, confs...); err != nil {
		return s.Base.Runtime.InitError(err)
	}

	// Every declared listener receives exactly the mapping Codefly allocated.
	for _, endpoint := range s.Endpoints {
		nm, err := resources.FindNetworkMapping(ctx, s.NetworkMappings, endpoint)
		if err != nil {
			return s.Base.Runtime.InitError(s.Wool.Wrapf(err, "endpoint %q (%s) is declared but no network mapping was proposed for it", endpoint.Name, endpoint.Api))
		}
		if err = s.EnvironmentVariables.AddEndpoints(ctx, []*basev1.NetworkMapping{nm}, resources.NewNativeNetworkAccess()); err != nil {
			return s.Base.Runtime.InitError(err)
		}
		net, err := resources.FindNetworkInstanceInNetworkMappings(ctx, s.NetworkMappings, endpoint, resources.NewNativeNetworkAccess())
		if err != nil {
			return s.Base.Runtime.InitError(err)
		}
		s.Infof("%s endpoint %q will run on %s", endpoint.Api, endpoint.Name, net.Address)
	}

	endpointAccesses := s.EnvironmentVariables.Endpoints()
	s.Wool.Trace("environment variables", wool.Field("endpoint", resources.MakeManyEndpointAccessSummary(endpointAccesses)))

	// A built image does not change when the source does, so there is nothing
	// for a watcher to rebuild.
	if s.Settings.HotReload && s.builtImage == nil {
		s.Wool.Trace("starting hot reload")
		// Add proto and swagger
		dependencies := newRequirements()
		dependencies.AddDependencies(
			builders.NewDependency("proto").WithPathSelect(shared.NewSelect("*.proto")),
		)
		dependencies.Localize(s.Location)
		s.Wool.Trace("setting up code watcher", wool.Field("dep", dependencies.All()))
		conf := services.NewWatchConfiguration(dependencies)
		err = s.SetupWatcher(ctx, conf, s.EventHandler)
		if err != nil {
			s.Wool.Warn("error in watcher", wool.ErrField(err))
		}
	} else {
		s.Wool.Trace("not hot-reloading")
	}

	if s.Watcher != nil {
		s.Watcher.Resume()
	}

	// A service started from its image compiles nothing, so no toolchain is
	// prepared for it here: preparing one meant a host with no usable Go
	// toolchain failed a run that needed none. Test, Lint and Build prepare it
	// when they are asked for (ensureToolchain).
	if s.builtImage == nil {
		s.toolchainMu.Lock()
		s.toolchainReady = false
		s.toolchainMu.Unlock()
		if err = s.ensureToolchain(ctx); err != nil {
			return s.Base.Runtime.InitErrorf(err, "cannot prepare the go runner")
		}
	}

	s.Wool.Trace("runner init done")

	s.Wool.Info("successful init of runner")

	return s.Base.Runtime.InitResponse()
}

// ensureToolchain creates and initializes the runner environment when the
// runtime holds none. Init does it for a run that compiles the source; a run
// that starts the built image leaves it to the first Test, Lint or Build.
func (s *Runtime) ensureToolchain(ctx context.Context) error {
	s.toolchainMu.Lock()
	defer s.toolchainMu.Unlock()
	if s.toolchainReady {
		return nil
	}
	if s.RunnerEnvironment == nil {
		s.Wool.Trace("creating runner")
		if err := s.CreateRunnerEnvironment(ctx); err != nil {
			return s.Wool.Wrapf(err, "cannot create runner environment")
		}
	}
	if err := s.RunnerEnvironment.Init(ctx); err != nil {
		s.Wool.Error("cannot init the go runner", wool.ErrField(err))
		return err
	}
	s.toolchainReady = true
	return nil
}

// Test, Lint and Build are the generic Go implementations, reached through
// ensureToolchain: on a run that started the built image they are the first
// thing to need a toolchain.
func (s *Runtime) Test(ctx context.Context, req *runtimev1.TestRequest) (*runtimev1.TestResponse, error) {
	if err := s.ensureToolchain(s.Wool.Inject(ctx)); err != nil {
		return nil, err
	}
	return s.Runtime.Test(ctx, req)
}

func (s *Runtime) Lint(ctx context.Context, req *runtimev1.LintRequest) (*runtimev1.LintResponse, error) {
	if err := s.ensureToolchain(s.Wool.Inject(ctx)); err != nil {
		return nil, err
	}
	return s.Runtime.Lint(ctx, req)
}

func (s *Runtime) Build(ctx context.Context, req *runtimev1.BuildRequest) (*runtimev1.BuildResponse, error) {
	if err := s.ensureToolchain(s.Wool.Inject(ctx)); err != nil {
		return nil, err
	}
	return s.Runtime.Build(ctx, req)
}

// nextGeneration opens a new start attempt and returns its generation.
func (s *Runtime) nextGeneration() uint64 {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	s.generation++
	return s.generation
}

// revokeReadiness records that nothing is serving any more, without claiming a
// failure: the binary was stopped on purpose, by a rebuild or by Stop.
//
// This is the one place that writes StartStatus outside a RuntimeWrapper
// helper, because the pinned contract has no helper for a non-error non-ready
// state (StartStatus is UNKNOWN | STARTED | ERROR, and both existing setters
// mean ERROR). It mirrors the wrapper's discipline exactly — the wrapper's
// lock, a freshly built status, and Failure left nil because this is not a
// failure. Replacing it with a core MarkRunnerReplaced() is tracked
// separately; keep every such write funnelled through here so there is one
// call site to migrate.
func (s *Runtime) revokeReadiness(message string) {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	s.Base.Runtime.Lock()
	defer s.Base.Runtime.Unlock()
	s.Base.Runtime.StartStatus = &runtimev1.StartStatus{State: runtimev1.StartStatus_UNKNOWN, Message: message}
}

// reportStartedBinary names the executable this start attempt launched, for
// StartStatus.started_artifact (runtime-started-artifact/v1).
//
// The runner environment owns that path and is asked for it: HostExecutable
// answers with the executable the last successful build produced as the HOST
// sees it, and refuses — rather than offering a path to substitute — when there
// is no such file, when the build was a Docker companion's (its executable
// exists only inside that container), or when the recorded path is not
// absolute, which a consumer refuses anyway. Reconstructing the path here from
// the runner's cache layout would be a second answer to a question that type
// answers, and it is the derivation this contract exists to end: the CLI used
// to derive every workload's build from the Go agents' .cache/native/main,
// which is why a service on any other agent was never delivered (cli#989).
//
// A compiled runtime starts its own build, so the executable alone identifies
// it and sources stays empty.
func (s *Runtime) reportStartedBinary() {
	exe, ok := s.RunnerEnvironment.HostExecutable()
	if !ok {
		// Said out loud rather than traced: this agent advertises the
		// capability, so a consumer that needs an artifact and is reported
		// none refuses by telling the user to implement a contract this agent
		// does implement.
		s.Wool.Warn("the runner names no host executable for this start, so no started artifact is reported",
			wool.Field("runtime-context", s.Base.Runtime.RuntimeContext.GetKind()))
		return
	}
	s.Base.Runtime.ReportStartedArtifact(&runtimev1.StartedArtifact{Executable: exe})
}

// commitStarted publishes STARTED for the start attempt in flight. It takes
// the same lock as reportRunnerExit, so committing before supervision is armed
// guarantees an immediate child exit lands strictly after — and therefore wins
// over — this response instead of being clobbered by it.
func (s *Runtime) commitStarted() (*runtimev1.StartResponse, error) {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	return s.Base.Runtime.StartResponse()
}

// reportRunnerExit fails the service because the binary of generation gen is
// gone. A newer generation already serving means gen was superseded and its
// exit is not this service's state.
func (s *Runtime) reportRunnerExit(gen uint64, err error) {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	if gen != s.generation {
		return
	}
	s.Base.Runtime.MarkRunnerExited(err)
}

// superviseRunner watches the binary of generation gen. Any exit it did not
// ask for revokes readiness — including a status-0 exit, which for a service
// that is supposed to keep listening is just as fatal as a crash.
func (s *Runtime) superviseRunner(runningContext context.Context, gen uint64, proc interface {
	Wait(ctx context.Context) error
}) {
	err := proc.Wait(runningContext)
	if runningContext.Err() != nil {
		// We cancelled runningContext (Stop or a hot-reload rebuild-replace)
		// — this exit is intentional, not a crash. Stay silent.
		return
	}
	// err may be nil if the binary exited cleanly without us asking —
	// still unexpected, but don't nil-deref when reporting it.
	if err != nil {
		s.Wool.Error("user binary exited unexpectedly", wool.ErrField(err))
	} else {
		s.Wool.Error("user binary exited unexpectedly (clean exit, context not cancelled)")
	}
	s.reportRunnerExit(gen, err)
}

// bindRunnerEnvironment publishes the runner environment and installs the
// build-output sink on it.
//
// The sink is installed here, once, instead of being swapped around each
// build. That field is read by the inherited Test / Build / Lint through
// GoModuleHandling, which run on their own gRPC goroutines: assigning it per
// build would be an unsynchronized write to a field those readers are
// concurrently loading.
func (s *Runtime) bindRunnerEnvironment(env *golanghelpers.GoRunnerEnvironment) {
	env.WithOutput(&s.buildLog)
	s.RunnerEnvironment = env
}

// buildBinary compiles the service and returns the build log alongside the
// error: go build reports syntax errors on the process output stream, so the
// exit error on its own says no more than "exit status 1".
func (s *Runtime) buildBinary(ctx context.Context) (string, error) {
	s.buildLog.reset()
	err := s.RunnerEnvironment.BuildBinary(ctx)
	return s.buildLog.snapshot(), err
}

// noBuildDiagnostics is what the go-build compressor yields for a log holding
// nothing actionable — empty, or only module-download chatter. Derived from
// the compressor so it tracks the spec instead of hardcoding its wording.
var noBuildDiagnostics = strings.TrimSpace(llmout.Compress("go", []string{"build"}, ""))

// compileDiagnostics reduces a raw build log to the compiler's own message,
// dropping module-download chatter and capping the size. Same treatment the
// inherited Build gives its output, for the same reason: this string is
// carried in StartStatus.Message and copied again into Failure.Message.
func compileDiagnostics(output string) string {
	compressed := strings.TrimSpace(llmout.Compress("go", []string{"build"}, output))
	if compressed == noBuildDiagnostics {
		return ""
	}
	return compressed
}

// serving reports whether this runtime holds something it started: the compiled
// binary, or the container of the built image.
func (s *Runtime) serving() bool {
	return s.runner != nil || s.builtContainer != nil
}

// stopServing stops what this runtime started. The caller holds startMu.
//
// The supervise goroutine's context is cancelled FIRST so it recognises an
// intentional stop (a hot-reload rebuild, an explicit Stop) and does not fire
// "exited unexpectedly" / MarkRunnerExited, which would tear the tree down. The
// handle is kept when the stop fails: a later Stop is the only way left to
// reach that process.
func (s *Runtime) stopServing(ctx context.Context) error {
	if s.runnerCancel != nil {
		s.runnerCancel()
		s.runnerCancel = nil
	}
	if s.runner != nil {
		if err := s.runner.Stop(ctx); err != nil {
			return err
		}
		s.runner = nil
	}
	if s.builtContainer != nil {
		if err := s.builtContainer.Shutdown(ctx); err != nil {
			return err
		}
		s.builtContainer = nil
	}
	return nil
}

// startEnvironment completes the service's environment with what only Start
// carries and returns the full set the process is handed.
func (s *Runtime) startEnvironment(ctx context.Context, req *runtimev1.StartRequest) ([]*resources.EnvironmentVariable, error) {
	// Add DependenciesNetworkMappings
	err := s.EnvironmentVariables.AddEndpoints(ctx, req.DependenciesNetworkMappings, resources.NetworkAccessFromRuntimeContext(s.Base.Runtime.RuntimeContext))
	if err != nil {
		return nil, err
	}

	// Add Fixture
	s.Wool.Debug("setting fixture", wool.Field("fixture", req.Fixture))
	s.EnvironmentVariables.SetFixture(req.Fixture)

	// Add per-service runtime overrides (--set <service>:KEY=VAL)
	s.EnvironmentVariables.AddOverrides(req.GetOverrides())

	envs, err := s.EnvironmentVariables.All()
	if err != nil {
		return nil, s.Wool.Wrapf(err, "getting environment variables")
	}
	return envs, nil
}

// startBuiltImage runs the image the run built from this service's recipe: the
// same artifact a deployment runs, with the environment a native start hands
// the binary and the ports Codefly allocated. Nothing is compiled and no source
// is mounted, so what serves is the image and only the image.
//
// The caller holds startMu and has opened generation gen.
func (s *Runtime) startBuiltImage(ctx context.Context, req *runtimev1.StartRequest, gen uint64) (*runtimev1.StartResponse, error) {
	startEnvs, err := s.startEnvironment(ctx, req)
	if err != nil {
		return s.Base.Runtime.StartError(err)
	}

	// Named and labelled as this service's image container, and for the run's
	// own build, local-only: an image missing from the engine fails the start
	// instead of being fetched from a registry.
	container, err := dockerrun.NewServiceImageEnvironment(ctx, s.builtImage, s.UniqueWithWorkspace(), s.Identity, s.builtImageLocal)
	if err != nil {
		return s.Base.Runtime.StartErrorf(err, "cannot run the built image %s", s.builtImage.FullName())
	}
	container.WithOutput(s.Logger)
	container.WithEnvironmentVariables(ctx, startEnvs...)
	for _, endpoint := range s.Endpoints {
		instance, err := resources.FindNetworkInstanceInNetworkMappings(ctx, s.NetworkMappings, endpoint, resources.NewContainerNetworkAccess())
		if err != nil {
			return s.Base.Runtime.StartErrorf(err, "cannot find %s network instance for endpoint %q", endpoint.Api, endpoint.Name)
		}
		container.WithPort(ctx, uint16(instance.Port))
	}

	// The handle is kept from here on, whatever Init answers: it may have
	// created the container before failing, and Stop is what removes it. A
	// container Init found and was refused is not held by the handle, so that
	// cleanup cannot touch another owner's.
	s.builtContainer = container
	// Init creates and starts the container, and refuses one whose process is
	// already gone, so an image that cannot boot fails this start.
	if err := container.Init(ctx); err != nil {
		return s.Base.Runtime.StartErrorf(err, "starting the built image %s", s.builtImage.FullName())
	}

	// Same order as a native start: STARTED is committed before supervision is
	// armed, so an immediate exit lands after it and wins.
	resp, err := s.commitStarted()
	if err != nil {
		return resp, err
	}
	runningContext, runnerCancel := context.WithCancel(s.Wool.Inject(context.Background()))
	s.runnerCancel = runnerCancel
	go s.superviseRunner(runningContext, gen, container)

	s.Wool.Forwardf("service started and running from its built image")

	return resp, nil
}

func (s *Runtime) Start(ctx context.Context, req *runtimev1.StartRequest) (*runtimev1.StartResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	// One attempt at a time. Overlapping attempts would each launch a binary
	// and clobber the other's runner handle, leaving a process that neither
	// Stop nor a later rebuild can reach — and the abandoned one's exit would
	// then be discarded as a superseded generation instead of failing the
	// service.
	s.startMu.Lock()
	defer s.startMu.Unlock()

	// Everything from here belongs to a new generation; whatever the previous
	// one does from now on cannot speak for this service.
	gen := s.nextGeneration()

	// Stop before replacing the runner. Cancel the old supervise goroutine's
	// context FIRST so it recognises this as an intentional stop (hot-reload
	// rebuild) and does not fire "exited unexpectedly" / MarkRunnerExited,
	// which would tear the tree down and abort the rebuild.
	if s.serving() {
		if err := s.stopServing(ctx); err != nil {
			return s.Base.Runtime.StartError(err)
		}
		s.revokeReadiness("rebuilding: the previous binary has been stopped")
	}

	if s.builtImage != nil {
		return s.startBuiltImage(ctx, req, gen)
	}

	s.Wool.Forwardf("building go binary...")

	buildStarted := time.Now()
	buildOutput, err := s.buildBinary(ctx)
	if err != nil {
		if diagnostics := compileDiagnostics(buildOutput); diagnostics != "" {
			err = fmt.Errorf("%w\n%s", err, diagnostics)
		}
		if s.Settings.HotReload {
			// The watcher stays armed, so fixing the source rebuilds in this
			// same session — but until it does, nothing is serving, and saying
			// otherwise makes a broken build look like a running service.
			s.Wool.Info("compile error, waiting for hot-reload")
		}
		return s.Base.Runtime.StartErrorf(err, "compilation failed")
	}
	s.Wool.Forwardf("go binary ready elapsed=%s", time.Since(buildStarted).Round(100*time.Millisecond))

	// runningContext is detached from the request ctx (the binary must outlive
	// the Start RPC) but cancellable, so an intentional stop can signal the
	// supervise goroutine below. Stored on the struct for Stop()/rebuild.
	runningContext, runnerCancel := context.WithCancel(s.Wool.Inject(context.Background()))
	s.runnerCancel = runnerCancel
	// Until the supervise goroutine below takes ownership of runningContext,
	// any early error return would leak this context — it'd only be cancelled
	// by some later Stop()/rebuild that happens to call s.runnerCancel. Cancel
	// it on every bail-out path until the goroutine is actually launched.
	superviseStarted := false
	defer func() {
		if !superviseStarted {
			runnerCancel()
			s.runnerCancel = nil
		}
	}()

	startEnvs, err := s.startEnvironment(ctx, req)
	if err != nil {
		return s.Base.Runtime.StartError(err)
	}

	// Now we run
	proc, err := s.RunnerEnvironment.Runner()
	if err != nil {
		return s.Base.Runtime.StartErrorf(err, "getting runner")
	}
	proc.WithEnvironmentVariables(ctx, startEnvs...)
	proc.WithOutput(s.Logger)

	s.runner = proc
	err = s.runner.Start(runningContext)
	if err != nil {
		return s.Base.Runtime.StartErrorf(err, "starting runner")
	}
	// Name what was started before committing STARTED: StartResponse stamps the
	// report on the status it builds and consumes it, so a report made after
	// that commit would belong to no start at all.
	s.reportStartedBinary()

	// Commit STARTED before arming supervision. A binary that dies instantly
	// would otherwise have its failure written first and then overwritten by
	// this response, leaving a dead service reported as running.
	resp, err := s.commitStarted()
	if err != nil {
		return resp, err
	}

	// Supervise the binary: if it exits (e.g. mind os.Exit(1) on a missing API
	// key), mark the runner failed so the codefly CLI's Follow loop sees it via
	// StartStatus and tears the whole tree down. Without this goroutine the
	// plugin happily idles while its child is dead.
	superviseStarted = true // the goroutine now owns runningContext's lifetime
	go s.superviseRunner(runningContext, gen, proc)

	s.Wool.Forwardf("service started and running")

	return resp, nil
}

// Information is INHERITED from *goruntime.Runtime. Build, Test and Lint
// delegate to it once a toolchain exists (ensureToolchain): the generic
// implementations shell out to go build / go test -json -cover / go vet with
// the RunnerEnvironment and SourceLocation this layer sets up.

func (s *Runtime) Stop(ctx context.Context, req *runtimev1.StopRequest) (*runtimev1.StopResponse, error) {
	defer s.Wool.Catch()

	ctx = s.Wool.Inject(ctx)

	// A teardown waits for any start attempt in flight. startMu owns runner and
	// runnerCancel, which this mutates, and interleaving with Start is not just
	// a stale status: the attempt's commitStarted would overwrite the stop with
	// STARTED and the artifact it reported, so a consumer would approve and
	// register a build for a process this call deliberately killed.
	s.startMu.Lock()
	defer s.startMu.Unlock()

	s.Wool.Trace("stopping service")
	if s.testProc != nil {
		s.Wool.Trace("stopping test process")
		_ = s.testProc.Stop(ctx)
		s.testProc = nil
	}
	if s.serving() {
		s.Wool.Trace("stopping runner")
		if err := s.stopServing(ctx); err != nil {
			return s.Base.Runtime.StopError(err)
		}
		s.revokeReadiness("stopped: no binary is serving")
		s.Wool.Trace("runner stopped")
	}

	// Tear down the file watcher. Cancelling it makes its Start goroutine run
	// `defer close(Events)` — the single close of the events channel, which also
	// unblocks the debounce handler. Stop must NOT close s.Events itself: that
	// second close raced the watcher goroutine into a "close of closed channel"
	// panic (crashing the agent on every shutdown, including Ctrl-C).
	s.Base.StopWatcher()

	s.Wool.Trace("base stopped")
	return s.Base.Runtime.StopResponse()
}

func (s *Runtime) Destroy(ctx context.Context, req *runtimev1.DestroyRequest) (*runtimev1.DestroyResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	// Same reason as Stop, plus one of its own: this removes cacheLocation, and
	// the executable a start attempt reports lives under it — a destroy that
	// interleaved would leave a consumer digesting a path that no longer exists.
	s.startMu.Lock()
	defer s.startMu.Unlock()

	s.Wool.Trace("destroying service")
	// Stop removes the container of a built image this process started. One a
	// previous process left behind is acquired by its name, and only when it
	// is bound to this service.
	if s.Base.Runtime.IsContainerRuntime() {
		if err := dockerrun.ShutdownServiceImageContainer(ctx, s.UniqueWithWorkspace(), s.Identity); err != nil {
			return s.Base.Runtime.DestroyError(err)
		}
	}
	err := golanghelpers.DestroyGoRuntime(ctx, s.Base.Runtime.RuntimeContext, goruntime.RuntimeImage,
		s.cacheLocation, s.Identity.WorkspacePath,
		path.Join(s.Identity.RelativeToWorkspace, s.Settings.GoSourceDir()),
		s.UniqueWithWorkspace())
	if err != nil {
		return s.Base.Runtime.DestroyError(err)
	}
	return s.Base.Runtime.DestroyResponse()
}

/* Details

 */

func (s *Runtime) EventHandler(event code.Change) error {
	// ignore changes to ".swagger.json":
	if strings.HasSuffix(event.Path, ".swagger.json") {
		return nil
	}
	s.Wool.Trace("stopping service for rebuild")
	if strings.HasSuffix(event.Path, ".proto") {
		s.Wool.Trace("proto change detected")
		// Because we read endpoints in Load
		s.Base.Runtime.DesiredLoad()
		return nil
	}
	s.Wool.Info("detected change requiring re-build", wool.Field("path", event.Path))
	s.Base.Runtime.DesiredStart()
	return nil
}
