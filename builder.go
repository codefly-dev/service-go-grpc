package main

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	goast "go/ast"
	"go/format"
	goparser "go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/imports"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/bufbuild/protocompile/ast"
	"github.com/bufbuild/protocompile/parser"
	"github.com/bufbuild/protocompile/reporter"
	"github.com/codefly-dev/core/agents/communicate"
	dockerhelpers "github.com/codefly-dev/core/agents/helpers/docker"
	"github.com/codefly-dev/core/agents/services"
	"github.com/codefly-dev/core/agents/services/upgrade"
	"github.com/codefly-dev/core/builders"
	"github.com/codefly-dev/core/companions/proto"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	agentv1 "github.com/codefly-dev/core/generated/go/codefly/services/agent/v1"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/core/languages"
	"github.com/codefly-dev/core/resources"
	golanghelpers "github.com/codefly-dev/core/runners/golang"
	"github.com/codefly-dev/core/shared"
	"github.com/codefly-dev/core/standards"
	"github.com/codefly-dev/core/wool"

	gobuilder "github.com/codefly-dev/service-go/pkg/builder"
)

// Builder is the gRPC specialization of the generic Go Builder.
//
// Embedding chain:
//
//	*gobuilder.Builder  — promotes Init, Update from generic, plus the
//	                      services.Base chain (Wool, Logger, Location,
//	                      Identity, Endpoints, Templates, …) through
//	                      *goservice.Service.
//	GoGrpc *Service     — go-grpc-specific state: richer Settings and
//	                      the three protocol endpoints.
//
// Inherited: Init, Update.
// Overridden: Load (adds gRPC/REST/Connect endpoint discovery), Sync
// (buf proto regen + dependency gRPC codegen), Build (custom Docker
// templating with SourceDir/ModuleRoot/BuildTarget), Deploy (k8s),
// Create (five-question Communicate flow + CreateEndpoints).
type Builder struct {
	*gobuilder.Builder

	GoGrpc *Service

	answers map[string]*agentv1.Answer
}

// NewBuilder composes a go-grpc Builder by constructing a generic
// gobuilder.Builder with go-grpc's template FS and requirements.
func NewBuilder(svc *Service) *Builder {
	return &Builder{
		Builder: gobuilder.New(svc.Service, gobuilder.BuildConfig{
			FactoryFS:     factoryFS,
			BuilderFS:     builderFS,
			DeploymentFS:  deploymentFS,
			Requirements:  newRequirements(),
			GoVersion:     GoVersion,
			AlpineVersion: AlpineVersion,
		}),
		GoGrpc: svc,
	}
}

// Load delegates to the generic Builder.Load (handles SourceLocation,
// CreationMode → GettingStarted, endpoint loading) and then adds
// go-grpc-specific gRPC/REST endpoint discovery.
func (s *Builder) Load(ctx context.Context, req *builderv1.LoadRequest) (*builderv1.LoadResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	// Generic handles SourceLocation / cacheLocation / CreationMode /
	// LoadEndpoints. After this call, s.Endpoints is populated.
	resp, err := s.Builder.Load(ctx, req)
	if err != nil {
		return resp, err
	}

	// The generic Load unmarshalled settings into the GENERIC Settings struct,
	// which has no rest-endpoint / connect-endpoint fields — so those were
	// silently dropped. Re-unmarshal into the richer go-grpc Settings so the
	// endpoint discovery below sees them (mirrors Runtime.Load).
	if err := s.Base.Load(ctx, req.Identity, s.GoGrpc.Settings); err != nil {
		return nil, s.Wool.Wrapf(err, "cannot load go-grpc settings")
	}

	// Creation mode: generic returned early with GettingStarted.
	if req.CreationMode != nil {
		return resp, nil
	}

	if settings := s.GoGrpc.Settings.PersistentLoopback; settings != nil {
		if err := settings.Validate(); err != nil {
			return s.Base.Builder.LoadError(err)
		}
		if len(s.Endpoints) != 0 {
			return s.Base.Builder.LoadError(fmt.Errorf("persistent-loopback services must not declare network endpoints"))
		}
		return resp, nil
	}
	if err := s.GoGrpc.discoverEndpoints(ctx); err != nil {
		return s.Base.Builder.LoadError(err)
	}
	return resp, nil
}

// Init, Update are INHERITED from *gobuilder.Builder.

// Sync stages every generator-owned artifact, then either reports or applies
// the exact deterministic file set. Buf remains the only protocol generator;
// Go, Rust, and TypeScript outputs are declared together in buf.gen.yaml.
func (s *Builder) Sync(ctx context.Context, request *builderv1.SyncRequest) (*builderv1.SyncResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	if err := s.GoGrpc.Settings.Validate(); err != nil {
		return s.Base.Builder.SyncError(err)
	}
	if s.GoGrpc.Settings.PersistentLoopback != nil {
		return s.Base.Builder.SyncResponse()
	}
	transaction, err := newSyncTransaction(s.Location, s.Identity.RelativeToWorkspace)
	if err != nil {
		return s.Base.Builder.SyncError(err)
	}
	defer func() { _ = transaction.Close() }()

	// Protocol input and output paths are service-root-relative, not derived
	// from the Go module root. This keeps the conventional proto/ + code/
	// layout while allowing an explicit nested source directory for existing
	// services. moduleRoot only scopes generated Go dependency stubs below.
	moduleRoot, _ := golanghelpers.SplitSourceDir(s.GoGrpc.Settings.GoSourceDir())
	protoDir := s.GoGrpc.Settings.protocolSourceDir()
	if err := transaction.CopyInput(protoDir); err != nil {
		return s.Base.Builder.SyncError(err)
	}
	if err := stageBufDirectoryInputs(transaction, protoDir); err != nil {
		return s.Base.Builder.SyncError(err)
	}
	if err := redirectEscapingBufOutputs(transaction.StageRoot(), protoDir); err != nil {
		return s.Base.Builder.SyncError(err)
	}

	scaffoldTargets, notRegenerated, err := generatedScaffoldTargets(s.Location, filepath.Join(s.Location, protoDir), s.Information.Service.Name.Title+"Service")
	if err != nil {
		return s.Base.Builder.SyncError(err)
	}
	plugins, err := readPlugins(filepath.Join(s.Location, "code"))
	if err != nil {
		return s.Base.Builder.SyncError(err)
	}
	if err := pluginsNeedTheScaffold(plugins, scaffoldTargets, notRegenerated); err != nil {
		return s.Base.Builder.SyncError(err)
	}
	if len(scaffoldTargets) == 0 {
		// The entrypoint only depends on the adapters' Configuration/NewServer
		// seam, not the proto service name. Keep a marked main current even
		// when the service owns its adapters (a custom or multi-service API).
		scaffoldTargets, _, err = generatedEntrypointTarget(s.Location)
		if err != nil {
			return s.Base.Builder.SyncError(err)
		}
	}
	if len(scaffoldTargets) > 0 {
		mainOnly := len(scaffoldTargets) == 1
		// Regenerating the REST adapter replaces any older, wildcard-open CORS
		// policy with the same-origin default. That silently blocks cross-origin
		// callers a service may have depended on, so surface the change and the
		// opt-in rather than letting it fail only in the browser.
		if s.GoGrpc.Settings.RestEndpoint && s.GoGrpc.Settings.Cors.DeniesCrossOrigin() {
			s.Wool.Warn("REST CORS defaults to same-origin: the regenerated adapter refuses all cross-origin requests. Set cors.allowed-origins or cors.allow-all in settings to permit cross-origin access.")
		}
		create := CreateConfiguration{Information: s.Information, Settings: s.GoGrpc.Settings, Envs: []string{}, ConnectOnly: s.GoGrpc.GrpcEndpoint == nil && s.GoGrpc.ConnectEndpoint != nil, CustomAdapters: mainOnly}
		if mainOnly {
			s.Wool.Warn("Custom adapters own listener binding: refreshed main preserves their port-only Configuration seam; native listeners must honor their resolved endpoint host.")
			// Custom adapters can own declared listeners with scaffolding off.
			// Only main is rendered here: its port lookups follow declarations,
			// without changing the service's adapter-generation settings.
			entrypointSettings := *s.GoGrpc.Settings
			entrypointSettings.RestEndpoint = len(resources.FindEndpointsByAPI(ctx, standards.REST, s.Endpoints)) > 0
			entrypointSettings.ConnectEndpoint = len(resources.FindEndpointsByAPI(ctx, standards.CONNECT, s.Endpoints)) > 0
			create.Settings = &entrypointSettings
			create.ConnectOnly = s.GoGrpc.GrpcEndpoint == nil && entrypointSettings.ConnectEndpoint
		} else {
			create.ProtoGoPackage, err = declaredServiceGoPackage(filepath.Join(s.Location, protoDir), s.Information.Service.Name.Title+"Service")
			if err != nil {
				return s.Base.Builder.SyncError(err)
			}
		}
		if err := create.nameDeclaredListeners(ctx, s.Endpoints); err != nil {
			return s.Base.Builder.SyncError(err)
		}
		create.GoModulePath, err = existingGoModule(filepath.Join(s.Location, moduleRoot, "go.mod"))
		if err != nil {
			return s.Base.Builder.SyncError(err)
		}
		create.Plugins = plugins
		generated := services.WithFactory(factoryFS).
			WithPathSelect(generatedScaffoldSelection{mainOnly: mainOnly}).
			WithOverride(shared.OverrideAll()).
			WithDestination("%s", transaction.StageRoot())
		if err := s.Templates(ctx, create, generated); err != nil {
			return s.Base.Builder.SyncError(err)
		}
		for _, target := range scaffoldTargets {
			if err := transaction.TrackFile(target); err != nil {
				return s.Base.Builder.SyncError(err)
			}
		}
	}

	bufRoot := filepath.Dir(filepath.Join(transaction.StageRoot(), protoDir))
	buf, err := proto.NewBuf(ctx, bufRoot)
	if err != nil {
		return s.Base.Builder.SyncError(err)
	}
	// Keep Buf's input cache inside this transaction. A cache outside the stage
	// survives discarded dry-run output and can silently accept drift on the
	// next Sync. Authoritative sync must regenerate, including after tampering.
	for _, relative := range s.GoGrpc.Settings.protocolOutputDirs() {
		// Stage each declared output root before running the generator so the
		// entire owned tree participates in the transaction.
		actualOutput := filepath.Join(s.Location, relative)
		if _, err := os.Lstat(actualOutput); err == nil {
			if err := transaction.CopyInput(relative); err != nil {
				return s.Base.Builder.SyncError(err)
			}
		} else if !os.IsNotExist(err) {
			return s.Base.Builder.SyncError(fmt.Errorf("stat generated output %q: %w", relative, err))
		}
		if err := transaction.TrackDirectory(relative); err != nil {
			return s.Base.Builder.SyncError(err)
		}
		buf.WithGeneratedDirs(filepath.Join(transaction.StageRoot(), relative))
	}
	if err := stageGoverningGoModules(transaction, s.GoGrpc.Settings.protocolOutputDirs()); err != nil {
		return s.Base.Builder.SyncError(err)
	}
	if err := transaction.TrackFile(filepath.Join(protoDir, "buf.lock")); err != nil {
		return s.Base.Builder.SyncError(err)
	}
	if err := buf.Generate(ctx); err != nil {
		return s.Base.Builder.SyncError(err)
	}

	s.Wool.Debug("dependencies", wool.Field("dependencies", s.Base.Service.ServiceDependencies))
	for _, dep := range s.Base.Service.ServiceDependencies {
		ep, err := resources.FindGRPCEndpointFromService(ctx, dep, s.DependencyEndpoints)
		if err != nil {
			return s.Base.Builder.SyncError(err)
		}
		if ep == nil {
			continue
		}
		destination := filepath.Join(moduleRoot, "external", dep.Unique())
		if err := transaction.TrackDirectory(destination); err != nil {
			return s.Base.Builder.SyncError(err)
		}
		if err := proto.GenerateGRPC(ctx, languages.GO, filepath.Join(transaction.StageRoot(), destination), dep.Unique(), ep); err != nil {
			return s.Base.Builder.SyncError(err)
		}
	}

	// protoc-gen-grpc-gateway emits `pkg.RequestType` for request types declared
	// in another proto package but omits the import, so the generated .pb.gw.go
	// does not compile. goimports below cannot repair it: its candidate scan keys
	// on the import path's last segment (v1), which never matches the package's
	// own name (jobsv1). Resolve those references against the freshly generated
	// tree and insert the missing imports before the goimports pass sorts them.
	moduleImports := make([]string, 0, len(s.GoGrpc.Settings.protocolOutputDirs()))
	for _, relative := range s.GoGrpc.Settings.protocolOutputDirs() {
		if relative == moduleRoot || pathContains(moduleRoot, relative) {
			moduleImports = append(moduleImports, relative)
		}
	}
	if err := addGeneratedCrossPackageImports(transaction.StageRoot(), filepath.Join(s.Location, moduleRoot, "go.mod"), moduleRoot, moduleImports); err != nil {
		return s.Base.Builder.SyncError(err)
	}

	// buf and the language plugins emit Go that the agent's own lint
	// (corecode.GoCodeServer, golang.org/x/tools/imports) can still flag as
	// needing a safe fix, because the two paths pinned different goimports
	// versions. Run the exact function the lint runs — same x/tools version, so
	// byte-identical output — over the staged tree so generated code is
	// lint-clean and sync-drift and lint agree on it.
	if err := formatStagedGo(transaction.StageRoot()); err != nil {
		return s.Base.Builder.SyncError(err)
	}

	changed, err := transaction.ChangedFiles()
	if err != nil {
		return s.Base.Builder.SyncError(err)
	}
	if !request.GetDryRun() {
		if err := transaction.Apply(); err != nil {
			return s.Base.Builder.SyncError(err)
		}
	}
	response, err := s.Base.Builder.SyncResponse()
	if err != nil {
		return response, err
	}
	response.ChangedFiles = changed
	return response, nil
}

// formatStagedGo rewrites every staged .go file through the same goimports pass
// the lint uses to decide a file "needs Fix". Applied to the generated output
// before it is compared and swapped in, so the code the agent produces already
// satisfies the agent's own formatting check. imports.Process leaves an
// already-clean file untouched, so this is idempotent and keeps sync
// deterministic.
//
// Formatting at the stage path is a valid stand-in for the lint's later run at
// the real path because imports.Process is path-independent for this input:
// with no LocalPrefix and no missing/unused imports it reduces to gofmt plus a
// std/non-std import sort, neither of which depends on the file's location.
// Generated protobuf can reference a cross-package type without importing it
// (#30); addGeneratedCrossPackageImports runs first and inserts those imports,
// so the no-missing-imports precondition holds by the time this pass runs.
func formatStagedGo(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		// Buf leaves a private .cache directory in the staging root. A
		// containerized generator can create it as a foreign UID, leaving it
		// unreadable; descending into it would abort a non-mutating sync with a
		// permission error. It never holds generator-owned .go output, so skip
		// it before WalkDir tries to read its entries.
		if entry.IsDir() && entry.Name() == syncCacheDir {
			return filepath.SkipDir
		}
		// Only regular .go files: a symlink ending in .go would be dereferenced
		// by the os.WriteFile below and truncate its target, possibly outside the
		// staged tree.
		if !entry.Type().IsRegular() || filepath.Ext(path) != ".go" {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// A file goimports cannot parse is left untouched rather than failing the
		// whole sync — the lint reports it separately, and sync has no more to add
		// than it did before this pass existed.
		fixed, err := imports.Process(path, content, &imports.Options{Comments: true})
		if err != nil {
			return nil
		}
		if bytes.Equal(content, fixed) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		return os.WriteFile(path, fixed, info.Mode().Perm())
	})
}

// addGeneratedCrossPackageImports inserts imports that a generated Go file
// references but does not declare — the protoc-gen-grpc-gateway cross-package
// request-type bug (#30). Every such reference resolves to a sibling package in
// the same freshly generated tree, so goOutputDirs are scanned twice: once to
// index each generated package by its declared name, then once more to add the
// missing import to any file that names a package it never imported. goModPath
// supplies the module path that turns a staged directory into an import path;
// when go.mod does not exist yet (e.g. during service creation) the repair is
// skipped, leaving the tree exactly as generated.
func addGeneratedCrossPackageImports(stageRoot, goModPath, moduleRoot string, goOutputDirs []string) error {
	modContent, err := os.ReadFile(goModPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	modulePath := modfile.ModulePath(modContent)
	if modulePath == "" {
		return nil
	}
	byName, err := generatedPackagePaths(stageRoot, filepath.Join(stageRoot, moduleRoot), modulePath, goOutputDirs)
	if err != nil {
		return err
	}
	for _, relative := range goOutputDirs {
		err := filepath.WalkDir(filepath.Join(stageRoot, relative), func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !entry.Type().IsRegular() || filepath.Ext(path) != ".go" {
				return nil
			}
			return insertMissingImports(path, byName)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// generatedPackagePaths maps each generated package's declared name to its
// import path. A name declared by two packages is dropped: a bare reference to
// it cannot be resolved to a single import, so it is left for the lint to flag.
func generatedPackagePaths(stageRoot, stageModuleRoot, modulePath string, goOutputDirs []string) (map[string]string, error) {
	byName := map[string]string{}
	ambiguous := map[string]struct{}{}
	for _, relative := range goOutputDirs {
		err := filepath.WalkDir(filepath.Join(stageRoot, relative), func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !entry.Type().IsRegular() || filepath.Ext(path) != ".go" {
				return nil
			}
			file, err := goparser.ParseFile(token.NewFileSet(), path, nil, goparser.PackageClauseOnly)
			if err != nil {
				return nil
			}
			name := file.Name.Name
			rel, err := filepath.Rel(stageModuleRoot, filepath.Dir(path))
			if err != nil {
				return err
			}
			importPath := modulePath + "/" + filepath.ToSlash(rel)
			if existing, ok := byName[name]; ok && existing != importPath {
				ambiguous[name] = struct{}{}
			}
			byName[name] = importPath
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for name := range ambiguous {
		delete(byName, name)
	}
	return byName, nil
}

// insertMissingImports adds an import for every generated package the file
// names through a selector but never imports. A selector prefix is treated as a
// package only when it matches a generated package name that is neither the
// file's own package nor already in its import block; the following goimports
// pass drops the import again if a local of the same name shadows it, so no
// scope analysis is needed here.
func insertMissingImports(path string, byName map[string]string) error {
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	file, err := goparser.ParseFile(fset, path, content, goparser.ParseComments)
	if err != nil {
		return nil
	}
	resolved := map[string]struct{}{file.Name.Name: {}}
	for _, spec := range file.Imports {
		resolved[importSpecName(spec)] = struct{}{}
	}
	missing := map[string]string{}
	goast.Inspect(file, func(node goast.Node) bool {
		selector, ok := node.(*goast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := selector.X.(*goast.Ident)
		if !ok {
			return true
		}
		if _, ok := resolved[ident.Name]; ok {
			return true
		}
		if importPath, ok := byName[ident.Name]; ok {
			missing[ident.Name] = importPath
		}
		return true
	})
	if len(missing) == 0 {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	for name, importPath := range missing {
		astutil.AddNamedImport(fset, file, name, importPath)
	}
	var buffer bytes.Buffer
	if err := format.Node(&buffer, fset, file); err != nil {
		return err
	}
	if bytes.Equal(content, buffer.Bytes()) {
		return nil
	}
	return os.WriteFile(path, buffer.Bytes(), info.Mode().Perm())
}

func importSpecName(spec *goast.ImportSpec) string {
	if spec.Name != nil {
		return spec.Name.Name
	}
	path := strings.Trim(spec.Path.Value, `"`)
	return path[strings.LastIndex(path, "/")+1:]
}

// generatedScaffoldSelect traverses only the directories required to reach
// generated service plumbing and selects only generator-owned Go files.
func generatedScaffoldSelect() shared.PathSelect {
	return generatedScaffoldSelection{}
}

type generatedScaffoldSelection struct{ mainOnly bool }

func (s generatedScaffoldSelection) Keep(name string) bool {
	if s.mainOnly {
		return name == "code" || name == "main.go.tmpl"
	}
	switch name {
	case "code", "pkg", "adapters", "plugins", "main.go.tmpl":
		return true
	default:
		return filepath.Ext(name) == ".tmpl" && filepath.Base(name) != "rpcs.go.tmpl" && bytes.HasSuffix([]byte(name), []byte("_gen.go.tmpl"))
	}
}

// generatedEntrypointTarget identifies the generator-owned entrypoint without
// claiming ownership of a service's hand-written adapters.
func generatedEntrypointTarget(root string) ([]string, string, error) {
	mainPath := filepath.Join(root, "code", "main.go")
	contents, err := os.ReadFile(mainPath)
	if os.IsNotExist(err) {
		return nil, "code/main.go does not exist", nil
	}
	if err != nil {
		return nil, "", err
	}
	if !bytes.Contains(contents, []byte("This code is generated by the agent")) {
		return nil, "code/main.go is hand-written (it carries no generated-code marker), so the scaffold is left alone", nil
	}
	return []string{filepath.Join("code", "main.go")}, "", nil
}

// generatedScaffoldTargets are the generator-owned files Sync regenerates. When
// there are none, the second result says why, so a caller that needed the
// scaffold (a listed plugin registry) can name the cause rather than drop it.
func generatedScaffoldTargets(root, protoRoot, expectedService string) ([]string, string, error) {
	if targets, reason, err := generatedEntrypointTarget(root); err != nil || len(targets) == 0 {
		return nil, reason, err
	}
	// The scaffold adapts the service's own service, and only that one: two
	// services in the file that declares it is a hand-written layout the scaffold
	// leaves alone. Other proto files under proto/ may declare more services, the
	// Codefly interfaces this service implements and serves through plugins; they
	// do not stop the scaffold from being kept current.
	owners, err := serviceProtoFiles(protoRoot, expectedService)
	if err != nil {
		return nil, "", err
	}
	switch len(owners) {
	case 0:
		return nil, fmt.Sprintf("no proto file under proto/ declares service %s", expectedService), nil
	case 1:
	default:
		return nil, fmt.Sprintf("service %s is declared in %d proto files (%s), so its own contract is ambiguous", expectedService, len(owners), strings.Join(relativeTo(protoRoot, owners), ", ")), nil
	}
	services, err := declaredProtoServices(owners[0])
	if err != nil {
		return nil, "", err
	}
	if len(services) != 1 || services[0] != expectedService {
		return nil, fmt.Sprintf("%s declares %s, not %s alone, a hand-written layout the scaffold leaves alone", filepath.Base(owners[0]), strings.Join(services, ", "), expectedService), nil
	}
	return []string{
		filepath.Join("code", "main.go"),
		filepath.Join("code", "pkg", "adapters", "connect_gen.go"),
		filepath.Join("code", "pkg", "adapters", "cors_gen.go"),
		filepath.Join("code", "pkg", "adapters", "grpc_gen.go"),
		filepath.Join("code", "pkg", "adapters", "rest_gen.go"),
		filepath.Join("code", "pkg", "adapters", "server_gen.go"),
		filepath.Join("code", "plugins", "registry_gen.go"),
	}, "", nil
}

// serviceProtoFiles are the proto files that declare the service's own
// service: proto/api.proto, the scaffold's layout, or else every file under
// proto/ that declares it, as a versioned layout keeps it (proto/<package>/
// <version>/api.proto). The scaffold is kept current only when there is
// exactly one.
func serviceProtoFiles(protoRoot, expectedService string) ([]string, error) {
	flat := filepath.Join(protoRoot, "api.proto")
	if _, err := os.Stat(flat); err == nil {
		return []string{flat}, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	var owners []string
	err := filepath.WalkDir(protoRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Ext(path) != ".proto" {
			return nil
		}
		services, err := declaredProtoServices(path)
		if err != nil {
			return err
		}
		for _, service := range services {
			if service == expectedService {
				owners = append(owners, path)
				break
			}
		}
		return nil
	})
	return owners, err
}

func relativeTo(root string, paths []string) []string {
	out := make([]string, len(paths))
	for i, path := range paths {
		if rel, err := filepath.Rel(root, path); err == nil {
			out[i] = rel
		} else {
			out[i] = path
		}
	}
	return out
}

func declaredProtoServices(root string) ([]string, error) {
	var services []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Ext(path) != ".proto" {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		node, parseErr := parser.Parse(path, file, reporter.NewHandler(nil))
		closeErr := file.Close()
		if parseErr != nil {
			return parseErr
		}
		if closeErr != nil {
			return closeErr
		}
		for _, declaration := range node.Decls {
			if service, ok := declaration.(*ast.ServiceNode); ok {
				services = append(services, service.Name.Val)
			}
		}
		return nil
	})
	return services, err
}

// dockerTemplating extends the core DockerTemplating with the runtime assets
// this repo's Dockerfile template copies into the final stage and the Alpine
// packages it installs there. Each entry is a
// path relative to the Docker build context, which the template reproduces at
// the same path under /app. The core struct has no field for them, so Build
// renders with this superset instead of going through golanghelpers.BuildGoDocker.
type dockerTemplating struct {
	ImageBindings []*builderv1.BuildImageInput
	golanghelpers.DockerTemplating
	RuntimeAssets   []string
	RuntimePackages []string
	BuildCommands   []BuildCommand
}

// ImagePorts names the conventional listeners documented in the image metadata.
func (dockerTemplating) ImagePorts() string {
	return fmt.Sprintf("%d %d", standards.Port(standards.REST), standards.Port(standards.GRPC))
}

// Build prepares the service's Docker recipe. Uses a custom DockerTemplating
// hook to split the Go source directory into module root + build target —
// go-grpc services may nest their main package under cmd/server rather than at
// the module root — and to copy declared runtime assets into the final stage.
func (s *Builder) Build(ctx context.Context, req *builderv1.BuildRequest) (*builderv1.BuildResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	if req.GetOutputDirectory() == "" {
		return s.Base.Builder.BuildError(fmt.Errorf("output_directory is required for CLI-owned image builds"))
	}
	if err := services.ValidateBuildRequestOutputDirectory(req); err != nil {
		return s.Base.Builder.BuildError(err)
	}
	// The recipe names the image the CLI builds and pushes, and that name comes
	// from the Docker build context. Reject its absence here: core's
	// DockerBuildRequest type-switches on BuildContext.Kind and dereferences a
	// nil BuildContext, which the agent's panic guard would turn into an UNKNOWN
	// build state — indistinguishable to the CLI from an agent that neither
	// failed nor emitted a plan.
	if req.GetBuildContext().GetDockerBuildContext() == nil {
		return s.Base.Builder.BuildError(fmt.Errorf("a docker build context is required to name the image the recipe builds"))
	}
	if settings := s.GoGrpc.Settings.PersistentLoopback; settings != nil {
		return s.buildPackagedImage(ctx, req, settings)
	}
	if s.GoGrpc.Settings.WithWorkspace {
		return s.Base.Builder.BuildError(fmt.Errorf("workspace image recipes require a Core contract supporting workspace build contexts"))
	}
	moduleRoot, _ := golanghelpers.SplitSourceDir(s.GoGrpc.Settings.GoSourceDir())
	if err := validateBuildCommandSources(filepath.Join(s.Location, moduleRoot), s.GoGrpc.Settings.BuildCommands); err != nil {
		return s.Base.Builder.BuildError(err)
	}
	if err := validateRuntimePackages(s.GoGrpc.Settings.RuntimePackages); err != nil {
		return s.Base.Builder.BuildError(err)
	}

	configure, assets, err := goDockerTemplating(
		s.GoGrpc.Settings,
		s.Identity.WorkspacePath,
		s.Location,
	)
	if err != nil {
		return s.Base.Builder.BuildError(err)
	}
	if err := validateRuntimeAssetSources(s.Location, assets); err != nil {
		return s.Base.Builder.BuildError(err)
	}
	return prepareGoDocker(ctx, s.Base.Builder, req,
		newRequirements(), builderFS, GoVersion, AlpineVersion, assets, s.GoGrpc.Settings.RuntimePackages, s.GoGrpc.Settings.BuildCommands, configure)
}

// The local templating superset carries runtime assets and runtime packages
// that the Core template parameters cannot express.
func prepareGoDocker(
	ctx context.Context,
	builder *services.BuilderWrapper,
	req *builderv1.BuildRequest,
	requirements *builders.Dependencies,
	builderFS embed.FS,
	goVersion, alpineVersion string,
	assets []string,
	packages []string,
	commands []BuildCommand,
	opts ...func(*golanghelpers.DockerTemplating),
) (*builderv1.BuildResponse, error) {
	w := wool.Get(ctx).In("go-grpc.prepareGoDocker")

	dockerRequest, err := builder.DockerBuildRequest(ctx, req)
	if err != nil {
		return builder.BuildError(w.Wrapf(err, "docker build request"))
	}

	image := builder.DockerImage(dockerRequest)
	if !dockerhelpers.IsValidDockerImageName(image.Name) {
		return builder.BuildError(fmt.Errorf("invalid docker image name: %s", image.Name))
	}

	templating := dockerTemplating{
		DockerTemplating: golanghelpers.DockerTemplating{
			Components:    requirements.All(),
			GoVersion:     goVersion,
			AlpineVersion: alpineVersion,
		},
		RuntimeAssets:   assets,
		RuntimePackages: packages,
		BuildCommands:   commands,
	}
	for _, opt := range opts {
		opt(&templating.DockerTemplating)
	}

	if err := resolveTemplateImages(&templating, req.GetBuildContext().GetDockerBuildContext().GetImageBindings()); err != nil {
		return builder.BuildError(err)
	}

	outputDir := req.GetOutputDirectory()
	// The path set this build is about to write is also the set the plan
	// claims: this agent emits a Dockerfile and its ignore file and nothing
	// else, and the application's inputs stay in the service directory the
	// recipe's context names.
	emitted, err := services.PrepareRecipeDestination(builderFS, outputDir)
	if err != nil {
		return builder.BuildError(err)
	}
	if err = builder.Templates(ctx, templating,
		services.WithBuilder(builderFS).WithDestination("%s", outputDir).WithOverride(shared.OverrideAll())); err != nil {
		return builder.BuildError(err)
	}
	return emitBuildPlan(builder, outputDir, image, emitted, goModuleDownloads(templating.DockerTemplating)...)
}

// goModuleProxyContext is the build context the Dockerfile reads the caller's
// prefetched Go modules from (the `gomodproxy` stage in the template).
const goModuleProxyContext = "gomodproxy"

// goModuleDownloads declares the module graph the recipe downloads, so the
// caller fetches it before any image build and the build needs no credential.
// It is declared only where the module root is a path in the recipe's build
// context — a service built from its own directory, which is the context
// ("."). A workspace build copies a different root and a build with no module
// root decides where go.mod is at build time; both keep fetching in the build.
func goModuleDownloads(templating golanghelpers.DockerTemplating) []services.RecipeOption {
	if templating.Workspace || templating.ModuleRoot == "" {
		return nil
	}
	return []services.RecipeOption{services.WithGoModuleDownloads(&builderv1.GoModuleDownload{
		ModuleRoot:   templating.ModuleRoot,
		ProxyContext: goModuleProxyContext,
	})}
}

// BuildCapabilities advertises what this agent supports. Core's builder client
// probes it before dispatching a Build that names an explicit Buildx builder and
// refuses the build when the agent does not answer true. Answering true is
// truthful precisely because Build emits a recipe: the builder, its cache
// imports/exports, and the buildx invocation are the CLI's to choose, so any
// selection the caller makes is honoured by construction. An agent that executed
// the build in-process would have to implement the selection to claim this.
func (s *Builder) BuildCapabilities(context.Context, *builderv1.BuildCapabilitiesRequest) (*builderv1.BuildCapabilitiesResponse, error) {
	inputs := buildImageInputs()
	if s.GoGrpc != nil && s.GoGrpc.Settings != nil && s.GoGrpc.Settings.PersistentLoopback != nil {
		inputs = []*builderv1.BuildImageInput{s.GoGrpc.Settings.PersistentLoopback.imageInput()}
	}
	return &builderv1.BuildCapabilitiesResponse{BuildxSelection: true, ExecutionContracts: []string{services.BuildImageBindingsContract}, ImageInputs: inputs}, nil
}

// emitBuildPlan records the rendered builder/ directory as a reproducible Docker
// build recipe instead of building an image in-process. The caller (the CLI)
// owns running docker buildx from the emitted plan.
func emitBuildPlan(builder *services.BuilderWrapper, outputDir string, image *resources.DockerImage, emitted []string, options ...services.RecipeOption) (*builderv1.BuildResponse, error) {
	plan, err := recipeBuildPlan(outputDir, image, emitted, options...)
	if err != nil {
		return builder.BuildError(err)
	}
	builder.WithBuildPlan(plan)
	return builder.BuildResponse()
}

// recipeBuildPlan inventories the files this build wrote at outputDir and
// returns a single-image build recipe for them. Dockerfile and dockerignore are
// named relative to outputDir (the caller's builder/ tree); the context is the
// service directory ("."), which the Dockerfile's COPY paths are written
// against. The CLI builds the recipe for both linux/amd64 and linux/arm64 and
// pushes a manifest list.
//
// The inventory scope is EMITTED, and saying so is the whole point: this agent
// writes a Dockerfile and an ignore file, and the build context is the service
// tree it never touches. A TREE claim would say the opposite — that this build
// "assembled the whole destination" — which would be untrue, and a caller that
// honours the contract would then build the recipe directory and find none of
// the sources the Dockerfile copies.
//
// Core owns the platform policy the CLI executor enforces (it refuses to push a
// recipe that omits the deployment architecture), so the platform list is read
// from there rather than restated here.
func recipeBuildPlan(outputDir string, image *resources.DockerImage, emitted []string, options ...services.RecipeOption) (*builderv1.DockerBuildPlan, error) {
	return services.SingleImageBuildPlan(outputDir, image.FullName(), services.RecipeBuildPlatforms(), emitted, options...)
}

// unsafeAssetChars are byte values that must not appear in a runtime asset
// path. Whitespace would make the generated `COPY <src> <dest>` tokenize into
// multiple sources; the glob metacharacters would make Docker expand the source
// (and leave the destination literal). Both yield a wrong or failing build, so
// only literal, whitespace-free paths are accepted.
const unsafeAssetChars = " \t\r\n\x00\\*?[]"

// validateRuntimeAssetPath rejects a declared runtime asset path that is not a
// clean, local path — absolute, escaping via "..", the service root itself, or
// carrying a character that would corrupt the generated COPY instruction.
func validateRuntimeAssetPath(asset string) error {
	if !filepath.IsLocal(asset) || filepath.Clean(asset) == "." || strings.ContainsAny(asset, unsafeAssetChars) {
		return fmt.Errorf("runtime asset %q must be a literal path below the service root", asset)
	}
	return nil
}

// runtimeAssets validates the service's declared runtime asset paths and maps
// each to its path within the Docker build context. contextPrefix is the
// service directory relative to the build-context root: empty when the service
// is the context, or the service-relative path in a workspace build whose
// context is the workspace root. The template reproduces each returned path at
// the same location under /app.
func runtimeAssets(settings *Settings, contextPrefix string) ([]string, error) {
	if len(settings.RuntimeAssets) == 0 {
		return nil, nil
	}
	assets := make([]string, 0, len(settings.RuntimeAssets))
	for _, asset := range settings.RuntimeAssets {
		if err := validateRuntimeAssetPath(asset); err != nil {
			return nil, err
		}
		source := filepath.ToSlash(filepath.Clean(asset))
		if contextPrefix != "" {
			source = filepath.ToSlash(filepath.Join(contextPrefix, source))
		}
		assets = append(assets, source)
	}
	return assets, nil
}

func goDockerTemplating(
	settings *Settings,
	workspaceRoot,
	serviceRoot string,
) (func(*golanghelpers.DockerTemplating), []string, error) {
	sourceDir := settings.GoSourceDir()
	moduleRoot, buildTarget := golanghelpers.SplitSourceDir(sourceDir)
	if !settings.WithWorkspace {
		assets, err := runtimeAssets(settings, "")
		if err != nil {
			return nil, nil, err
		}
		return func(d *golanghelpers.DockerTemplating) {
			d.SourceDir = sourceDir
			d.ModuleRoot = moduleRoot
			d.BuildTarget = buildTarget
			d.WithCGO = settings.WithCGO
		}, assets, nil
	}
	// A workspace may expose a module through a symlink: the canonical
	// saas-starter checkout keeps its module at module/ and symlinks
	// modules/<name> -> ../module to satisfy a `layout: modules` workspace.
	// The build context tars the real tree, so the in-image path must target
	// the real directory, not a symlink that cannot be followed once copied.
	// Consumers install real directories, so resolving is a no-op there.
	// Resolve both roots together or neither: mixing a resolved root with an
	// unresolved one (e.g. when serviceRoot does not exist on disk yet) would
	// cross the /var vs /private/var boundary and compute a bogus ".." path.
	resolvedWorkspace, workspaceErr := filepath.EvalSymlinks(workspaceRoot)
	resolvedService, serviceErr := filepath.EvalSymlinks(serviceRoot)
	if workspaceErr != nil || serviceErr != nil {
		resolvedWorkspace, resolvedService = workspaceRoot, serviceRoot
	}
	relativeService, err := filepath.Rel(resolvedWorkspace, resolvedService)
	if err != nil || relativeService == ".." || strings.HasPrefix(relativeService, ".."+string(filepath.Separator)) {
		return nil, nil, fmt.Errorf("service directory %q is outside workspace %q", serviceRoot, workspaceRoot)
	}
	assets, err := runtimeAssets(settings, relativeService)
	if err != nil {
		return nil, nil, err
	}
	return func(d *golanghelpers.DockerTemplating) {
		d.SourceDir = filepath.ToSlash(filepath.Join(relativeService, sourceDir))
		d.ModuleRoot = filepath.ToSlash(filepath.Join(relativeService, moduleRoot))
		d.BuildTarget = buildTarget
		d.ContextRoot = workspaceRoot
		d.Workspace = true
		d.WithCGO = settings.WithCGO
	}, assets, nil
}

// Upgrade bumps Go module dependencies (go get -u=patch by default,
// go get -u with --major, then go mod tidy). Runs at the Go source root.
func (s *Builder) Upgrade(ctx context.Context, req *builderv1.UpgradeRequest) (*builderv1.UpgradeResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)
	dir := s.Local("%s", s.GoGrpc.Settings.GoSourceDir())
	res, err := upgrade.Golang(ctx, dir, upgrade.Options{
		IncludeMajor: req.IncludeMajor,
		DryRun:       req.DryRun,
		Only:         req.Only,
	})
	if err != nil {
		return s.Base.Builder.UpgradeError(err)
	}
	return s.Base.Builder.UpgradeResponse(res.Changes, res.LockfileDiff)
}

// DeploymentParameters carries the go-grpc-specific values the deployment
// templates consume through .Deployment.Parameters: the optional workload
// ServiceAccount, which optional listeners the service serves, and the health
// contract it declares. The http (grpc-gateway) and connect listeners bind
// only when their endpoint is enabled, so the templates emit each
// container/service port and probe only for a port the process actually binds
// — a grpc-only service must not advertise http, and a connect service must
// advertise its port.
type DeploymentParameters struct {
	PersistentLoopback *PersistentLoopbackSpec
	ConnectOnly        bool
	ServiceAccount     *ServiceAccountSpec
	// RestPort and ConnectPort are the ports the manifest advertises for the
	// conventional rest and connect endpoints, 0 when nothing serves them.
	// They are NOT the `rest-endpoint` / `connect-endpoint` settings: those say
	// who writes the handler, never whether the endpoint exists. See
	// conventionalPort.
	RestPort    uint32
	ConnectPort uint32
	Health      HealthSpec
	// NamedPorts are the listeners of the service's named endpoints: every
	// declared endpoint beyond the conventional grpc, rest and connect ones
	// (a second endpoint serving the same API under its own name, say). Each
	// carries the port Codefly resolved for it, which is the port the process
	// binds, so the container and the Service advertise exactly that.
	NamedPorts []NamedPort
}

// RPCPort and RPCPortName select the listener that serves gRPC health.
func (p DeploymentParameters) RPCPort() uint32 {
	if p.ConnectOnly {
		return p.ConnectPort
	}
	return uint32(standards.Port(standards.GRPC))
}

func (p DeploymentParameters) RPCPortName() string {
	if p.ConnectOnly {
		return "connect"
	}
	return "grpc"
}

// NamedPort is one named endpoint's listener as the deployment advertises it.
type NamedPort struct {
	// Name is the Service port name: the endpoint's API, then its name, so a
	// mesh that detects protocol from the port-name prefix reads it correctly.
	Name string
	Port uint32
	// AppProtocol is derived from the endpoint API, never its chosen name.
	AppProtocol string
}

// conventionalEndpoints are the listeners the templates always know: grpc is
// served unconditionally, rest and connect when enabled.
var conventionalEndpoints = map[string]bool{standards.GRPC: true, standards.REST: true, standards.CONNECT: true}

// The ports the scaffolded handlers bind, and so the ports advertised for a
// conventional endpoint whose handler the agent writes.
var (
	restContainerPort    = uint32(standards.Port(standards.REST))
	connectContainerPort = uint32(standards.Port(standards.CONNECT))
)

// conventionalPort is the port the manifest advertises for one of the
// conventional endpoints (rest, connect), or 0 when nothing serves it.
//
// A service serves such an endpoint in one of two ways, and BOTH have to be
// advertised:
//
//   - the agent scaffolds the handler (`rest-endpoint: true`), which binds the
//     conventional port; or
//   - the service DECLARES the endpoint and owns the listener itself
//     (`rest-endpoint: false` plus an endpoint named `rest`), which is how a
//     service keeps a hand-written gateway that the scaffold would replace.
//
// The setting says who writes the handler, never whether the endpoint exists.
// Gating the port on the setting alone left the second case with an address
// every consumer resolves — Codefly allocates the endpoint a port and hands it
// out — and no port behind it, so the call was refused at the mesh rather than
// answered. A declared endpoint is advertised on the port Codefly resolved for
// it, which is the port the process binds.
func conventionalPort(ctx context.Context, mappings []*basev1.NetworkMapping, name string, scaffolded bool, scaffoldPort uint32) (uint32, error) {
	for _, mapping := range mappings {
		endpoint := mapping.GetEndpoint()
		if endpoint == nil || endpoint.GetName() != name {
			continue
		}
		instance, err := resources.FindNetworkInstanceInNetworkMappings(ctx, mappings, endpoint, resources.NewContainerNetworkAccess())
		if err != nil || instance == nil || instance.GetPort() == 0 {
			return 0, fmt.Errorf("endpoint %q has no in-cluster port to advertise: %v", name, err)
		}
		return instance.GetPort(), nil
	}
	// No declared endpoint. The scaffold still binds its port when enabled, so
	// keep advertising it; a service with neither advertises nothing.
	if scaffolded {
		return scaffoldPort, nil
	}
	return 0, nil
}

// namedPorts derives the named listeners from the service's own network
// mappings: the in-cluster (container) address of every non-conventional
// endpoint. An endpoint that resolved no in-cluster port is a render error —
// the process would bind a port the manifest never advertises.
func namedPorts(ctx context.Context, mappings []*basev1.NetworkMapping) ([]NamedPort, error) {
	var out []NamedPort
	seen := make(map[uint32]string)
	for _, mapping := range mappings {
		endpoint := mapping.GetEndpoint()
		if endpoint == nil || conventionalEndpoints[endpoint.GetName()] {
			continue
		}
		instance, err := resources.FindNetworkInstanceInNetworkMappings(ctx, mappings, endpoint, resources.NewContainerNetworkAccess())
		if err != nil || instance == nil || instance.GetPort() == 0 {
			return nil, fmt.Errorf("endpoint %q has no in-cluster port to advertise: %v", endpoint.GetName(), err)
		}
		name := fmt.Sprintf("%s-%s", endpoint.GetApi(), endpoint.GetName())
		if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
			return nil, fmt.Errorf("endpoint %q cannot name a Service port %q: %s", endpoint.GetName(), name, strings.Join(errs, "; "))
		}
		if owner, exists := seen[instance.GetPort()]; exists {
			return nil, fmt.Errorf("endpoints %q and %q resolve to the same port %d", owner, endpoint.GetName(), instance.GetPort())
		}
		seen[instance.GetPort()] = endpoint.GetName()
		port := NamedPort{Name: name, Port: instance.GetPort()}
		// The agent does not generate a named endpoint's listener, so the
		// declaration follows the endpoint's declared API. Connect carries
		// native gRPC over h2c, which http would downgrade to HTTP/1.1 at an
		// L7 hop, so it declares http2. A service that declares Connect and
		// serves plain HTTP/1.1 contradicts its own declaration; the manifest
		// does not paper over that.
		switch api := endpoint.GetApi(); {
		case api == standards.CONNECT:
			port.AppProtocol = "http2"
		case standards.IsHTTPBasedAPI(api):
			port.AppProtocol = "http"
		}
		out = append(out, port)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Deploy applies the k8s manifests in templates/deployment. It mirrors
// golanghelpers.DeployGoKubernetes but threads the service-account spec, the
// service's declared listeners, and its declared health contract into the
// templates so pods can run under an annotated, workload-identity SA rather
// than the namespace default, the manifest advertises exactly the ports the
// service serves, and the probes speak the health contract the service serves.
func (s *Builder) Deploy(ctx context.Context, req *builderv1.DeploymentRequest) (*builderv1.DeploymentResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	if err := s.GoGrpc.Settings.Validate(); err != nil {
		return s.Base.Builder.DeployError(err)
	}

	return s.Base.Builder.DeployKustomize(ctx, req, services.KustomizeDeployment{
		EnvironmentVariables: s.EnvironmentVariables,
		Templates:            deploymentFS,
		Inputs:               services.ApplicationDeploymentInputs(),
		Parameters: DeploymentParameters{
			ServiceAccount:     s.GoGrpc.Settings.ServiceAccount,
			PersistentLoopback: s.GoGrpc.Settings.PersistentLoopback,
			Health:             s.GoGrpc.Settings.Health.Normalized(),
		},
		Prepare: func(ctx context.Context, deployment *services.KustomizeDeploymentContext) error {
			if s.GoGrpc.Settings.PersistentLoopback != nil {
				return nil
			}
			mappings := deployment.Request.GetNetworkMappings()
			connectOnly := s.GoGrpc.GrpcEndpoint == nil && s.GoGrpc.ConnectEndpoint != nil
			namedMappings := mappings
			connectName := standards.CONNECT
			if connectOnly {
				// Core permits a sole Connect endpoint with a custom name. It is
				// still the scaffolded listener, not an additional named port.
				connectName = s.GoGrpc.ConnectEndpoint.Name
				namedMappings = nil
				for _, mapping := range mappings {
					if resources.EndpointDestination(mapping.GetEndpoint()) != resources.EndpointDestination(s.GoGrpc.ConnectEndpoint) {
						namedMappings = append(namedMappings, mapping)
					}
				}
			}
			ports, err := namedPorts(ctx, namedMappings)
			if err != nil {
				return err
			}
			rest, err := conventionalPort(ctx, mappings, standards.REST, s.GoGrpc.Settings.RestEndpoint, restContainerPort)
			if err != nil {
				return err
			}
			connect, err := conventionalPort(ctx, mappings, connectName, s.GoGrpc.Settings.ConnectEndpoint, connectContainerPort)
			if err != nil {
				return err
			}
			parameters := deployment.Parameters.(DeploymentParameters)
			parameters.ConnectOnly = connectOnly
			parameters.NamedPorts = ports
			parameters.RestPort = rest
			parameters.ConnectPort = connect
			deployment.Parameters = parameters
			return nil
		},
	})
}

// CreateEndpoints materializes gRPC / REST / Connect Endpoint resources
// from the proto and openapi descriptors scaffolded by Create.
func (s *Builder) CreateEndpoints(ctx context.Context) error {
	grpc, err := resources.LoadGrpcAPI(ctx, shared.Pointer(s.Local(standards.ProtoPath)))
	if err != nil {
		return s.Wool.Wrapf(err, "cannot load grpc api")
	}
	endpoint := s.Base.BaseEndpoint(standards.GRPC)
	s.GoGrpc.GrpcEndpoint, err = resources.NewAPI(ctx, endpoint, resources.ToGrpcAPI(grpc))
	if err != nil {
		return s.Wool.Wrapf(err, "cannot create grpc api")
	}
	s.Endpoints = append(s.Endpoints, s.GoGrpc.GrpcEndpoint)

	if s.GoGrpc.Settings.RestEndpoint {
		rest, err := resources.LoadRestAPI(ctx, shared.Pointer(s.Local(standards.OpenAPIPath)))
		if err != nil {
			return s.Wool.Wrapf(err, "cannot create openapi api")
		}
		endpoint = s.Base.BaseEndpoint(standards.REST)
		s.GoGrpc.RestEndpoint, err = resources.NewAPI(ctx, endpoint, resources.ToRestAPI(rest))
		if err != nil {
			return s.Wool.Wrapf(err, "cannot create openapi api")
		}
		s.Endpoints = append(s.Endpoints, s.GoGrpc.RestEndpoint)
	}

	if s.GoGrpc.Settings.ConnectEndpoint {
		endpoint = s.Base.BaseEndpoint(standards.CONNECT)
		s.GoGrpc.ConnectEndpoint, err = resources.NewAPI(ctx, endpoint, resources.ToHTTPAPI(&basev1.HttpAPI{}))
		if err != nil {
			return s.Wool.Wrapf(err, "cannot create connect api")
		}
		// NewAPI maps HttpAPI → "http"; override to the actual protocol tag.
		s.GoGrpc.ConnectEndpoint.Api = standards.CONNECT
		s.Endpoints = append(s.Endpoints, s.GoGrpc.ConnectEndpoint)
	}
	return nil
}

// Options returns the five-question set shown during `codefly add service`.
func (s *Builder) Options() []*agentv1.Question {
	return []*agentv1.Question{
		communicate.NewConfirm(&agentv1.Message{Name: HotReload, Message: "Code hot-reload (Recommended)?", Description: "codefly can restart your service when code changes are detected 🔎"}, true),
		communicate.NewConfirm(&agentv1.Message{Name: DebugSymbols, Message: "Start with debug symbols?", Description: "Build the go binary with debug symbol to use stack debugging"}, false),
		communicate.NewConfirm(&agentv1.Message{Name: RaceConditionDetectionRun, Message: "Start with race condition detection?", Description: "Build the go binary with race condition detection"}, false),
		communicate.NewConfirm(&agentv1.Message{Name: RestEndpointSetting, Message: "Automatic REST generation (Recommended)?", Description: "codefly can generate a REST server that stays magically 🪄 synced to your gRPC definition -- the easiest way to do REST"}, true),
		communicate.NewConfirm(&agentv1.Message{Name: ConnectEndpointSetting, Message: "Connect endpoint (browser-native RPC)?", Description: "Expose a ConnectRPC endpoint for type-safe browser clients — serves Connect, gRPC, and gRPC-Web on a single port"}, false),
	}
}

// CreateConfiguration is the template context passed to factory templates.
type CreateConfiguration struct {
	// ConnectOnly is derived from declared endpoints, never a user setting.
	ConnectOnly bool
	// CustomAdapters means Sync owns only main, not the listener Configuration.
	CustomAdapters bool
	// GrpcEndpointName, RestEndpointName and ConnectEndpointName are the
	// declared names of the listeners main resolves, set only where a name is
	// not its API's own. Empty for a new service, whose endpoints are named
	// after their APIs. See nameDeclaredListeners.
	GrpcEndpointName    string
	RestEndpointName    string
	ConnectEndpointName string
	*services.Information
	Settings *Settings
	Envs     []string
	// Plugins are the service's active plugins (code/plugins/plugins.yaml),
	// rendered into plugins/registry_gen.go during Sync. Create has none.
	Plugins []PluginEntry
	// ProtoGoPackage is the existing service's declared go_package during sync.
	// Create leaves it empty and uses the factory's conventional package.
	ProtoGoPackage string
	// GoModulePath is the module path the service's existing go.mod declares.
	// Empty for a brand-new service, which takes the factory default.
	GoModulePath string
}

// nameDeclaredListeners records the declared name of each listener main
// resolves. Core lets a sole endpoint of an API carry any name, and the
// composition keys that endpoint's carrier by its name and API. An SDK query
// that gives only the API takes the API for the name, so a Connect listener
// declared as `grpc` was looked up as `connect`: no carrier, and the service
// panicked at start. Core's conventional finders select the endpoint here, as
// discoverEndpoints does, and main names it whenever the two differ.
func (c *CreateConfiguration) nameDeclaredListeners(ctx context.Context, endpoints []*basev1.Endpoint) error {
	for _, listener := range []struct {
		api  string
		find func(context.Context, []*basev1.Endpoint) (*basev1.Endpoint, error)
		name *string
	}{
		{standards.GRPC, resources.FindGRPCEndpoint, &c.GrpcEndpointName},
		{standards.REST, resources.FindRestEndpoint, &c.RestEndpointName},
		{standards.CONNECT, resources.FindConnectEndpoint, &c.ConnectEndpointName},
	} {
		*listener.name = ""
		if len(resources.FindEndpointsByAPI(ctx, listener.api, endpoints)) == 0 {
			continue
		}
		endpoint, err := listener.find(ctx, endpoints)
		if err != nil {
			return fmt.Errorf("cannot select the %s listener main resolves: %w", listener.api, err)
		}
		if endpoint.Name != listener.api {
			*listener.name = endpoint.Name
		}
	}
	return nil
}

// GoModule is the Go module path every generated import is rooted at. The
// service's own go.mod is authoritative: it is the user's file, and a module
// path that is a fetchable URL is what lets another module import this one.
// Rendering the service name in its place (`module chat`) made sync rewrite
// imports to a path Go cannot fetch. Only a service with no go.mod yet gets
// the service name.
func (c CreateConfiguration) GoModule() string {
	if c.GoModulePath != "" {
		return c.GoModulePath
	}
	return c.Service.Name.DNSCase
}

func (c CreateConfiguration) GeneratedGoImport() string {
	if c.ProtoGoPackage != "" {
		value, _, _ := strings.Cut(c.ProtoGoPackage, ";")
		return value
	}
	return c.GoModule() + "/pkg/gen"
}

// existingGoModule reads the module path an existing go.mod declares, or ""
// when there is no go.mod (a service being created) or it names no module.
func existingGoModule(goModPath string) (string, error) {
	content, err := os.ReadFile(goModPath)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return modfile.ModulePath(content), nil
}

func (c CreateConfiguration) GeneratedConnectImport() string {
	name := "gen"
	if c.ProtoGoPackage != "" {
		value, alias, found := strings.Cut(c.ProtoGoPackage, ";")
		name = filepath.Base(value)
		if found {
			name = alias
		}
	}
	return c.GeneratedGoImport() + "/" + name + "connect"
}

// declareHealthCapability records that the scaffolded gRPC server registers
// grpc.health.v1.Health, so a service created from it gets semantic probes
// instead of transport-only ones.
//
// An existing declaration always wins. Load populates Settings from the
// service's own service.codefly.yaml before Create runs, so a service that has
// already been created arrives here carrying whatever health contract its
// author wrote — and CreateResponse persists these settings back to that file.
// Overwriting would rewrite a customized service's "tcp" into "grpc" and then
// probe it for a health service it may never have registered. Sync does not
// call this at all, for the same reason.
func (s *Builder) declareHealthCapability() {
	if s.GoGrpc.Settings.Health != nil {
		return
	}
	s.GoGrpc.Settings.Health = &HealthSpec{Mode: HealthModeGrpc}
}

// Create applies factory templates and creates the gRPC endpoint resources.
// Overrides generic Create: go-grpc scaffolding needs .proto preservation
// and endpoint creation after template application.
func (s *Builder) Create(ctx context.Context, _ *builderv1.CreateRequest) (*builderv1.CreateResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	if s.Base.Builder.CreationMode != nil && s.Base.Builder.CreationMode.Communicate && s.answers != nil {
		if err := s.populateSettingsFromAnswers(); err != nil {
			return s.Base.Builder.CreateError(err)
		}
	} else {
		if err := s.populateSettingsFromDefaults(); err != nil {
			return s.Base.Builder.CreateError(err)
		}
	}

	s.declareHealthCapability()

	create := CreateConfiguration{Information: s.Information, Settings: s.GoGrpc.Settings, Envs: []string{}}
	moduleRoot, _ := golanghelpers.SplitSourceDir(s.GoGrpc.Settings.GoSourceDir())
	modulePath, err := existingGoModule(filepath.Join(s.Location, moduleRoot, "go.mod"))
	if err != nil {
		return s.Base.Builder.CreateError(err)
	}
	create.GoModulePath = modulePath
	ignore := shared.NewIgnore("go.work*", "service.generation.codefly.yaml")
	override := shared.OverrideException(shared.NewIgnore("*.proto"))

	if err := s.Templates(ctx, create, services.WithFactory(factoryFS).WithPathSelect(ignore).WithOverride(override)); err != nil {
		return s.Base.Builder.CreateError(err)
	}

	// Create must leave a service in the same canonical state as Sync. The
	// factory contains readable starter artifacts, while Buf and the generated
	// scaffold transaction own the authoritative protocol output. Running that
	// transaction before returning prevents a newly added service from failing
	// the very first sync-drift gate.
	syncResponse, err := s.Sync(ctx, &builderv1.SyncRequest{})
	if err != nil {
		return s.Base.Builder.CreateError(s.Wool.Wrapf(err, "synchronize generated service"))
	}
	if err := syncResponseError(syncResponse); err != nil {
		return s.Base.Builder.CreateError(s.Wool.Wrapf(err, "synchronize generated service"))
	}

	if err := s.CreateEndpoints(ctx); err != nil {
		return nil, s.Wool.Wrapf(err, "cannot create endpoints")
	}

	return s.Base.Builder.CreateResponse(ctx, s.GoGrpc.Settings)
}

// syncResponseError converts the Builder protocol's in-band lifecycle status
// into a Go error for internal composition. Builder RPC methods intentionally
// encode domain failures in their response and return a nil transport error;
// checking only the second return value would let Create report success after
// generation failed.
func syncResponseError(response *builderv1.SyncResponse) error {
	if response == nil || response.GetState() == nil {
		return fmt.Errorf("sync returned no status")
	}
	state := response.GetState()
	if state.GetState() == builderv1.SyncStatus_SUCCESS {
		return nil
	}
	message := strings.TrimSpace(state.GetMessage())
	if message == "" {
		message = state.GetState().String()
	}
	return fmt.Errorf("%s", message)
}

func (s *Builder) populateSettingsFromAnswers() error {
	var err error
	if s.GoGrpc.Settings.HotReload, err = communicate.Confirm(s.answers, HotReload); err != nil {
		return err
	}
	if s.GoGrpc.Settings.DebugSymbols, err = communicate.Confirm(s.answers, DebugSymbols); err != nil {
		return err
	}
	if s.GoGrpc.Settings.RaceConditionDetectionRun, err = communicate.Confirm(s.answers, RaceConditionDetectionRun); err != nil {
		return err
	}
	if s.GoGrpc.Settings.RestEndpoint, err = communicate.Confirm(s.answers, RestEndpointSetting); err != nil {
		return err
	}
	if s.GoGrpc.Settings.ConnectEndpoint, err = communicate.Confirm(s.answers, ConnectEndpointSetting); err != nil {
		return err
	}
	return nil
}

func (s *Builder) populateSettingsFromDefaults() error {
	opts := s.Options()
	var err error
	if s.GoGrpc.Settings.HotReload, err = communicate.GetDefaultConfirm(opts, HotReload); err != nil {
		return err
	}
	if s.GoGrpc.Settings.DebugSymbols, err = communicate.GetDefaultConfirm(opts, DebugSymbols); err != nil {
		return err
	}
	if s.GoGrpc.Settings.RaceConditionDetectionRun, err = communicate.GetDefaultConfirm(opts, RaceConditionDetectionRun); err != nil {
		return err
	}
	if s.GoGrpc.Settings.RestEndpoint, err = communicate.GetDefaultConfirm(opts, RestEndpointSetting); err != nil {
		return err
	}
	if s.GoGrpc.Settings.ConnectEndpoint, err = communicate.GetDefaultConfirm(opts, ConnectEndpointSetting); err != nil {
		return err
	}
	return nil
}

// Communicate collects answers for the five Options questions.
func (s *Builder) Communicate(stream builderv1.Builder_CommunicateServer) error {
	asker := communicate.NewQuestionAsker(stream)
	answers, err := asker.RunSequence(s.Options())
	if err != nil {
		return err
	}
	s.answers = answers
	return nil
}

//go:embed templates/factory
var factoryFS embed.FS

//go:embed templates/builder
var builderFS embed.FS

//go:embed templates/deployment
var deploymentFS embed.FS
