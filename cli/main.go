package main

import (
	"archive/zip"
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

var mokaVersion = "0.5.0-dev"

const requiredJDK = 25

const enableNativeAccessArg = "--enable-native-access=ALL-UNNAMED"

type stringSliceFlag []string

func (values *stringSliceFlag) String() string { return strings.Join(*values, " ") }
func (values *stringSliceFlag) Set(value string) error {
	*values = append(*values, value)
	return nil
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func runCLI(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "help", "-h", "--help":
		if len(args) == 1 || len(args) == 2 && (args[1] == "help" || args[1] == "-h" || args[1] == "--help") {
			printUsage(stdout)
			return 0
		}
		if len(args) != 2 {
			fmt.Fprintln(stderr, "Usage: moka help [command]")
			return 2
		}
		if helpFor(args[1]) == nil {
			fmt.Fprintf(stderr, "moka help: unknown command %q; run 'moka help' to list commands\n", args[1])
			return 2
		}
		args = []string{args[1], "--help"}
	}

	switch args[0] {
	case "run":
		return cmdRun(args[1:], stdin, stdout, stderr)
	case "build":
		return cmdBuild(args[1:], stdout, stderr)
	case "test":
		return cmdTest(args[1:], stdin, stdout, stderr)
	case "lint":
		return cmdLint(args[1:], stdout, stderr)
	case "new", "init":
		return cmdProject(args[0], args[1:], stdout, stderr)
	case "add":
		return cmdAdd(args[1:], stdout, stderr)
	case "sync":
		return cmdSync(args[1:], stdout, stderr)
	case "deps":
		return cmdDeps(args[1:], stdout, stderr)
	case "daemon":
		return cmdDaemon(args[1:], stdout, stderr)
	case "clean":
		return cmdClean(args[1:], stdout, stderr)
	case "setup":
		return cmdSetup(args[1:], stdout, stderr)
	case "version", "-v", "--version":
		return cmdVersion(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "moka: unknown command %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

const quickstart = "moka new hello && moka run hello"

type commandDoc struct{ name, args, summary, examples string }

var commandHelp = []commandDoc{
	{"run", "[flags] [file.java|app.jar|dir] [args...]", "Run a Java source file, executable JAR, or project (default: current directory). Arguments after the target go to main.", `moka run Hello.java world
  moka run app.jar world`},
	{"build", "[flags] [file.java|dir]", "Build a self-contained JAR from a file or project (default: current directory).", "moka build -o app.jar ."},
	{"test", "[flags] [dir]", `Run tests in src/test with assertions enabled. Use non-private void test*() methods or JUnit 5.
void test*() tests run at the same time on threads, one per processor. Tests that share state need --threads 1, or threads = 1 under [test] in moka.toml.`, `moka test --filter EchoTest#testEcho --json
  moka test --threads 1`},
	{"lint", "[flags] [file.java|dir]", "Check a Java file, or src/main and src/test of a project (default: current directory).", "moka lint --file src/main/Main.java --json"},
	{"new", "[flags] <path>", "Create a project in a new directory.", quickstart},
	{"init", "[flags] [path]", "Initialize an existing directory (default: current directory).", "moka init ."},
	{"add", "[flags] <path|repo@ref|group:artifact:version>", "Add one dependency to the current moka.toml. --test and --processor are mutually exclusive.", `moka add github.com/xgrimauu/moka-web@v0.3.0
  moka add --name moka-web ../moka-web
  moka add --test org.junit.jupiter:junit-jupiter:5.11.4`},
	{"sync", "[dir]", "Resolve project dependencies and refresh moka.lock.", "moka sync ."},
	{"deps", "[--json] [dir]", "List project dependencies and their use of reflection.", "moka deps --json ."},
	{"daemon", "<start|stop|status>", "Manage the compiler worker.", "moka daemon status"},
	{"clean", "[dir | --all-projects | --all]", `Remove the build outputs of one project (default: current directory): what run, build and test would reuse for its current sources, with or without --enable-preview. Dependencies, other projects and the compiler worker stay.
Outputs built with an explicit --release stay. An output that an identical checkout, or a project that depends on this one, shares is removed too, and that project recompiles it once.`, `moka clean
  moka clean --all-projects
  moka clean --all`},
	{"setup", "[--offline]", "Install Moka's JDK 25 or validate MOKA_JAVA_HOME.", "moka setup"},
	{"version", "", "Show the moka version and detected JDK.", "moka version"},
}

func helpFor(name string) *commandDoc {
	for i := range commandHelp {
		if commandHelp[i].name == name {
			return &commandHelp[i]
		}
	}
	return nil
}

func (cmd commandDoc) usage() string {
	return strings.TrimSpace(cmd.name + " " + cmd.args)
}

func printUsage(writer io.Writer) {
	fmt.Fprintf(writer, `moka - fast Java build and run tool

Quickstart (installer sets up JDK %d):
  %s

Usage:
`, requiredJDK, quickstart)
	for _, cmd := range commandHelp {
		fmt.Fprint(writer, "  moka "+cmd.usage())
		if cmd.name == "new" || cmd.name == "init" {
			fmt.Fprint(writer, "  "+cmd.summary)
		}
		fmt.Fprintln(writer)
	}
	fmt.Fprintln(writer, "\nRun 'moka help <command>' for flags and examples.")
}

func commandFlags(name string, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	// Wait for Parse to distinguish a help request from a usage error.
	flags.Usage = func() {}
	return flags
}

func flagExitCode(flags *flag.FlagSet, stdout io.Writer, err error) int {
	w, code := flags.Output(), 2
	if errors.Is(err, flag.ErrHelp) {
		w, code = stdout, 0
	}
	cmd := helpFor(flags.Name())
	fmt.Fprintf(w, "Usage: moka %s\n%s\n\nExamples:\n  %s\n", cmd.usage(), cmd.summary, cmd.examples)
	first := true
	flags.VisitAll(func(f *flag.Flag) {
		if first {
			fmt.Fprintln(w, "\nFlags:")
			first = false
		}
		label := "-" + f.Name
		if len(f.Name) > 1 {
			label = "-" + label
		}
		value, usage := flag.UnquoteUsage(f)
		if value != "" {
			label += " <" + value + ">"
		}
		if f.DefValue != "" && f.DefValue != "false" {
			usage += " (default: " + f.DefValue + ")"
		}
		fmt.Fprintf(w, "  %-20s %s\n", label, usage)
	})
	return code
}

func resolveToolchain() (string, JDK, error) {
	cacheDir, err := resolveCacheDir()
	if err != nil {
		return "", JDK{}, err
	}
	jdk, err := detectJDK()
	if err == nil && jdk.MajorVersion != requiredJDK {
		err = fmt.Errorf("found %s at %s", jdk.Version, jdk.Home)
	}
	if err != nil {
		if !hasJavaOverride() {
			return "", JDK{}, fmt.Errorf("run `moka setup` for JDK %d: %w", requiredJDK, err)
		}
		hint := fmt.Sprintf("unset MOKA_JAVA_HOME and run `moka setup`, or set MOKA_JAVA_HOME to the path of a JDK %d installation", requiredJDK)
		if runtime.GOOS == "darwin" {
			hint += fmt.Sprintf("\nOn macOS, if installed:\n  export MOKA_JAVA_HOME=\"$(/usr/libexec/java_home -F -v %d)\"", requiredJDK)
		}
		return "", JDK{}, fmt.Errorf("JDK %d required, %w; %s", requiredJDK, err, hint)
	}
	return cacheDir, jdk, nil
}

func loadProjectDeps(jdk JDK, cacheDir, targetPath string, options *CompileOptions, explicitMain *string) (*Manifest, ResolvedDeps, time.Duration, error) {
	if !isExistingDir(targetPath) {
		return nil, ResolvedDeps{}, 0, nil
	}
	manifest, hasManifest, err := loadManifest(targetPath)
	if err != nil || !hasManifest {
		return nil, ResolvedDeps{}, 0, err
	}
	if options.Release == "" {
		options.Release = manifest.javacRelease()
	}
	if explicitMain != nil && *explicitMain == "" && manifest.Main != "" {
		*explicitMain = manifest.Main
	}
	depsStart := time.Now()
	deps, err := resolveProjectDeps(jdk, cacheDir, targetPath, manifest, *options, false)
	return manifest, deps, time.Since(depsStart), err
}

func countReflectionDeps(entries []DepInfo) int {
	count := 0
	for _, entry := range entries {
		if entry.UsesReflection {
			count++
		}
	}
	return count
}

func reorderFlags(args []string, valueFlags ...string) []string {
	takesValue := make(map[string]bool, len(valueFlags)*2)
	for _, flagName := range valueFlags {
		name := strings.TrimLeft(flagName, "-")
		takesValue["-"+name] = true
		takesValue["--"+name] = true
	}
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			flags = append(flags, arg)
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
			if takesValue[arg] {
				if i+1 == len(args) {
					return flags // Let flag.Parse report the missing value, not consume a positional argument.
				}
				i++
				flags = append(flags, args[i])
			}
		} else {
			positional = append(positional, arg)
		}
	}
	return append(flags, positional...)
}

func cmdRun(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	totalStart := time.Now()
	flagSet := commandFlags("run", stderr)

	var options CompileOptions
	var explicitMain string
	var showTiming bool
	var jvmArgs stringSliceFlag

	flagSet.StringVar(&options.Release, "release", "", "target Java release `version`")
	flagSet.BoolVar(&options.EnablePreview, "enable-preview", false, "enable preview features")
	flagSet.StringVar(&explicitMain, "main", "", "main `class` to execute")
	flagSet.Var(&jvmArgs, "jvm-arg", "extra JVM `argument` (repeatable)")
	flagSet.BoolVar(&options.NoCache, "no-cache", false, "bypass build cache")
	flagSet.BoolVar(&options.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	flagSet.BoolVar(&showTiming, "timing", false, "print timings")

	if err := flagSet.Parse(args); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}

	remainingArgs := flagSet.Args()
	targetPath := "."
	var programArgs []string
	if len(remainingArgs) > 0 {
		if strings.HasPrefix(remainingArgs[0], "-") {
			programArgs = remainingArgs
		} else {
			targetPath = remainingArgs[0]
			programArgs = remainingArgs[1:]
		}
	}

	cacheDir, jdk, err := resolveToolchain()
	if err != nil {
		fmt.Fprintf(stderr, "moka run: %v\n", err)
		return 1
	}

	javaArgs := make([]string, 0, len(jvmArgs)+len(programArgs)+4)
	if options.EnablePreview {
		javaArgs = append(javaArgs, "--enable-preview")
	}
	javaArgs = append(javaArgs, jvmArgs...)
	if strings.HasSuffix(targetPath, ".jar") && !isExistingDir(targetPath) {
		javaArgs = append(javaArgs, "-jar", targetPath)
		javaArgs = append(javaArgs, programArgs...)
		runStart := time.Now()
		exitCode, err := execJava(jdk.Java, javaArgs, stdin, stdout, stderr)
		if showTiming {
			fmt.Fprintf(stderr, "moka: run %s, total %s\n", formatDuration(time.Since(runStart)), formatDuration(time.Since(totalStart)))
		}
		if err != nil {
			fmt.Fprintf(stderr, "moka run: %v\n", err)
			return 1
		}
		return exitCode
	}

	manifest, deps, depsDuration, err := loadProjectDeps(jdk, cacheDir, targetPath, &options, &explicitMain)
	if err != nil {
		printCompileError(stderr, "run", err)
		return 1
	}
	if manifest != nil && manifest.NativeAccess {
		javaArgs = append(javaArgs, enableNativeAccessArg)
	}

	compileResult, err := compileTargetWithInputs(jdk, cacheDir, targetPath, options, deps.BuildInputs())
	if err != nil {
		printCompileError(stderr, "run", err)
		return 1
	}
	if strings.TrimSpace(compileResult.Diagnostics) != "" {
		fmt.Fprint(stderr, compileResult.Diagnostics)
	}

	absTarget, _ := filepath.Abs(targetPath)
	mainClass, err := selectMainClass(compileResult.MainClasses, filepath.Base(absTarget), explicitMain)
	if err != nil {
		fmt.Fprintf(stderr, "moka run: %v\n", err)
		return 1
	}

	runClasspath := []string{compileResult.ClassesDir}
	if mainResourcesDir := projectResourcesDir(targetPath, "main"); mainResourcesDir != "" {
		runClasspath = append(runClasspath, mainResourcesDir)
	}
	runClasspath = append(runClasspath, deps.Classpaths()...)
	javaArgs = append(javaArgs, "-cp", strings.Join(runClasspath, string(os.PathListSeparator)), mainClass)
	javaArgs = append(javaArgs, programArgs...)

	runStart := time.Now()
	exitCode, err := execJava(jdk.Java, javaArgs, stdin, stdout, stderr)
	runDuration := time.Since(runStart)

	if showTiming {
		printStageTiming(stderr, depsDuration, len(deps.AllEntries()), compileResult, "run", runDuration, time.Since(totalStart))
	}

	if err != nil {
		fmt.Fprintf(stderr, "moka run: %v\n", err)
		return 1
	}
	return exitCode
}

func cmdBuild(args []string, stdout, stderr io.Writer) int {
	totalStart := time.Now()
	reorderedArgs := reorderFlags(args, "o", "release", "main")

	flagSet := commandFlags("build", stderr)

	var options CompileOptions
	var outputPath string
	var explicitMain string
	var showTiming bool

	flagSet.StringVar(&outputPath, "o", "", "output `path` (.jar file or classes directory)")
	flagSet.StringVar(&options.Release, "release", "", "target Java release `version`")
	flagSet.BoolVar(&options.EnablePreview, "enable-preview", false, "enable preview features")
	flagSet.StringVar(&explicitMain, "main", "", "main `class` for the JAR manifest")
	flagSet.BoolVar(&options.NoCache, "no-cache", false, "bypass build cache")
	flagSet.BoolVar(&options.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	flagSet.BoolVar(&showTiming, "timing", false, "print timings")

	if err := flagSet.Parse(reorderedArgs); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}

	positionalArgs := flagSet.Args()
	if len(positionalArgs) > 1 {
		fmt.Fprintln(stderr, "moka build: expected a single <file.java|dir>")
		return 2
	}
	targetPath := "."
	if len(positionalArgs) == 1 {
		targetPath = positionalArgs[0]
	}

	cacheDir, jdk, err := resolveToolchain()
	if err != nil {
		fmt.Fprintf(stderr, "moka build: %v\n", err)
		return 1
	}

	manifest, deps, depsDuration, err := loadProjectDeps(jdk, cacheDir, targetPath, &options, &explicitMain)
	if err != nil {
		printCompileError(stderr, "build", err)
		return 1
	}

	compileResult, err := compileTargetWithInputs(jdk, cacheDir, targetPath, options, deps.BuildInputs())
	if err != nil {
		printCompileError(stderr, "build", err)
		return 1
	}
	if strings.TrimSpace(compileResult.Diagnostics) != "" {
		fmt.Fprint(stderr, compileResult.Diagnostics)
	}

	absTarget, _ := filepath.Abs(targetPath)
	targetLabel := filepath.Base(absTarget)
	if outputPath == "" {
		baseName := strings.TrimSuffix(targetLabel, ".java")
		if manifest != nil && manifest.Name != "" {
			baseName = manifest.Name
		}
		outputPath = baseName + ".jar"
	}

	mainResourcesDir := projectResourcesDir(targetPath, "main")

	packStart := time.Now()
	if strings.HasSuffix(outputPath, ".jar") {
		mainClass := explicitMain
		if mainClass == "" {
			if detected, err := selectMainClass(compileResult.MainClasses, targetLabel, ""); err == nil {
				mainClass = detected
			}
		}
		if err := writeFatJar(outputPath, compileResult.ClassesDir, mainResourcesDir, deps.Classpaths(), mainClass, manifest != nil && manifest.NativeAccess); err != nil {
			fmt.Fprintf(stderr, "moka build: write jar %s: %v\n", outputPath, err)
			return 1
		}
	} else {
		if err := copyClassesDir(compileResult.ClassesDir, outputPath); err != nil {
			fmt.Fprintf(stderr, "moka build: write classes to %s: %v\n", outputPath, err)
			return 1
		}
		if mainResourcesDir != "" {
			if err := copyClassesDir(mainResourcesDir, outputPath); err != nil {
				fmt.Fprintf(stderr, "moka build: write resources to %s: %v\n", outputPath, err)
				return 1
			}
		}
	}
	packDuration := time.Since(packStart)

	if showTiming {
		printStageTiming(stderr, depsDuration, len(deps.AllEntries()), compileResult, "output", packDuration, time.Since(totalStart))
	}

	return 0
}

func printStageTiming(stderr io.Writer, depsDuration time.Duration, depCount int, compileResult CompileResult, stageLabel string, stageDuration, totalDuration time.Duration) {
	var parts []string
	if depCount > 0 {
		parts = append(parts, fmt.Sprintf("deps %s (%d)", formatDuration(depsDuration), depCount))
	}
	parts = append(parts,
		fmt.Sprintf("compile %s (%s)", formatDuration(compileResult.Duration), compileModeLabel(compileResult)),
		fmt.Sprintf("%s %s", stageLabel, formatDuration(stageDuration)),
		fmt.Sprintf("total %s", formatDuration(totalDuration)),
	)
	fmt.Fprintf(stderr, "moka: %s\n", strings.Join(parts, ", "))
}

func cmdLint(args []string, stdout, stderr io.Writer) int {
	reorderedArgs := reorderFlags(args, "file", "release")
	flagSet := commandFlags("lint", stderr)

	var options LintOptions
	var asJSON bool
	var strict bool
	var showTiming bool

	flagSet.StringVar(&options.File, "file", "", "single Java `file` to lint")
	flagSet.BoolVar(&asJSON, "json", false, "output diagnostics as JSON")
	flagSet.BoolVar(&strict, "strict", false, "treat warn rules as blocking errors")
	flagSet.StringVar(&options.Release, "release", "", "target Java release `version`")
	flagSet.BoolVar(&options.EnablePreview, "enable-preview", false, "enable preview features")
	flagSet.BoolVar(&options.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	flagSet.BoolVar(&showTiming, "timing", false, "print timings")

	if err := flagSet.Parse(reorderedArgs); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}

	positionalArgs := flagSet.Args()
	if len(positionalArgs) > 1 {
		fmt.Fprintln(stderr, "moka lint: expected at most one directory or file")
		return 2
	}

	projectDir := "."
	if len(positionalArgs) == 1 {
		if strings.HasSuffix(positionalArgs[0], ".java") && options.File == "" {
			options.File = positionalArgs[0]
		} else {
			projectDir = positionalArgs[0]
		}
	}

	cacheDir, jdk, err := resolveToolchain()
	if err != nil {
		fmt.Fprintf(stderr, "moka lint: %v\n", err)
		return 1
	}

	lintResult, err := runLint(jdk, cacheDir, projectDir, options)
	if err != nil {
		fmt.Fprintf(stderr, "moka lint: %v\n", err)
		return 1
	}

	workingDir, _ := os.Getwd()
	if asJSON {
		outputDiagnostics := make([]LintDiagnostic, len(lintResult.Diagnostics))
		for i, diagnostic := range lintResult.Diagnostics {
			diagnostic.File = displayLintPath(diagnostic.File, workingDir)
			outputDiagnostics[i] = diagnostic
		}
		encoded, err := json.MarshalIndent(outputDiagnostics, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "moka lint: encode json: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(encoded))
	} else {
		for _, diagnostic := range lintResult.Diagnostics {
			displayPath := displayLintPath(diagnostic.File, workingDir)
			if diagnostic.Column > 0 {
				fmt.Fprintf(stdout, "%s:%d:%d %s [%s] %s\n", displayPath, diagnostic.Line, diagnostic.Column, diagnostic.Severity, diagnostic.Rule, diagnostic.Message)
			} else {
				fmt.Fprintf(stdout, "%s:%d %s [%s] %s\n", displayPath, diagnostic.Line, diagnostic.Severity, diagnostic.Rule, diagnostic.Message)
			}
		}
	}

	if showTiming {
		mode := "direct"
		if lintResult.UsedWorker {
			mode = "worker"
		}
		fmt.Fprintf(stderr, "moka: lint %s (%s, %d files, %d findings)\n",
			formatDuration(lintResult.Duration),
			mode,
			lintResult.FileCount,
			len(lintResult.Diagnostics),
		)
	}

	if hasBlockingLintFindings(lintResult.Diagnostics, lintResult.Manifest, strict) {
		return 1
	}
	return 0
}

func cmdProject(command string, args []string, stdout, stderr io.Writer) int {
	flagSet := commandFlags(command, stderr)
	manifest := Manifest{Main: "Main"}
	flagSet.Func("name", "project `name` (default: directory name)", func(value string) error {
		if value == "" {
			return errors.New("project name cannot be empty")
		}
		manifest.Name = value
		return nil
	})
	flagSet.StringVar(&manifest.Org, "org", "", "organization `identifier` (e.g. com.example)")
	flagSet.IntVar(&manifest.Java, "java", requiredJDK, "target Java release `version`")
	if err := flagSet.Parse(reorderFlags(args, "name", "org", "java")); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}

	if flagSet.NArg() > 1 {
		fmt.Fprintf(stderr, "moka %s: expected at most one path; use --name to set the project name\n", command)
		return 2
	}
	path := flagSet.Arg(0)
	if command == "init" && flagSet.NArg() == 0 {
		path = "."
	}
	if path == "" {
		fmt.Fprintf(stderr, "moka %s: expected a non-empty <path>\n", command)
		return 2
	}
	dir, err := filepath.Abs(path)
	if err != nil {
		fmt.Fprintf(stderr, "moka %s: %v\n", command, err)
		return 1
	}
	if manifest.Name == "" {
		manifest.Name = filepath.Base(dir)
	}
	name := manifest.Name
	if strings.TrimSpace(name) == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) ||
		!utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		fmt.Fprintf(stderr, "moka %s: invalid project name %q; use --name with a single filename\n", command, name)
		return 2
	}
	if manifest.Java <= 0 || manifest.Java > requiredJDK {
		fmt.Fprintf(stderr, "moka %s: --java must be a positive release no newer than %d\n", command, requiredJDK)
		return 2
	}

	if err := initProject(dir, command == "new", &manifest); err != nil {
		fmt.Fprintf(stderr, "moka %s: %v\n", command, err)
		return 1
	}
	verb := "initialized"
	if command == "new" {
		verb = "created"
	}
	fmt.Fprintf(stdout, "%s %s (java %d) in %s\n", verb, name, manifest.Java, dir)
	if command == "new" {
		if strings.HasPrefix(path, "-") {
			path = "./" + path
		}
		fmt.Fprintf(stdout, "  moka run '%s'\n", strings.ReplaceAll(path, "'", `'\''`))
	}
	return 0
}

func initProject(dir string, create bool, manifest *Manifest) error {
	if create {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return err
		}
		if err := os.Mkdir(dir, 0o755); errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("destination %q already exists; use `moka init` for an existing directory", dir)
		} else if err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("directory %q does not exist; use `moka new` to create it", dir)
	}
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := root.Lstat(manifestFileName); err == nil {
		return fmt.Errorf("moka.toml already exists in %q", dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, path := range []string{"src", "src/main", "src/test"} {
		if info, err := root.Stat(path); err == nil && info.IsDir() {
			continue
		}
		if err := root.Mkdir(path, 0o755); err != nil {
			return err
		}
	}
	starter := fmt.Sprintf(`public class Main {
    public static void main(String[] args) {
        System.out.println(%s);
    }
}
`, javaStringLiteral("Hello from "+manifest.Name+"!"))
	if err := writeNewFile(root, "src/main/Main.java", starter); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return writeNewFile(root, manifestFileName, formatManifest(manifest))
}

func writeNewFile(root *os.Root, path, content string) error {
	file, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(content); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func cmdAdd(args []string, stdout, stderr io.Writer) int {
	reorderedArgs := reorderFlags(args, "name")
	flagSet := commandFlags("add", stderr)

	var alias string
	var asProcessor bool
	var asTest bool
	flagSet.StringVar(&alias, "name", "", "dependency `alias` for a local path or Git repository")
	flagSet.BoolVar(&asProcessor, "processor", false, "add as a compile-time JSR-269 annotation processor")
	flagSet.BoolVar(&asTest, "test", false, "add as a test-only source or JAR dependency")

	if err := flagSet.Parse(reorderedArgs); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}
	if asProcessor && asTest {
		fmt.Fprintln(stderr, "moka add: cannot combine --processor and --test")
		return 2
	}
	if flagSet.NArg() != 1 {
		fmt.Fprintln(stderr, "moka add: expected a dependency spec (<path>, <repo>@<ref>, or <group>:<artifact>:<version>)")
		return 2
	}
	spec := strings.TrimSpace(flagSet.Arg(0))

	workingDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "moka add: %v\n", err)
		return 1
	}
	manifest, exists, err := loadManifest(workingDir)
	if err != nil {
		fmt.Fprintf(stderr, "moka add: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintln(stderr, "moka add: no moka.toml found; run `moka init` first")
		return 1
	}

	originalManifest, _ := os.ReadFile(filepath.Join(workingDir, manifestFileName))
	restore := func() {
		if len(originalManifest) > 0 {
			_ = writeFileAtomic(filepath.Join(workingDir, manifestFileName), originalManifest)
		}
	}

	var section, entryKey, entryValue, addedLabel string
	if asProcessor {
		if manifest.Processors == nil {
			manifest.Processors = make(map[string]string)
		}
		if isLocalDepSpec(workingDir, spec) {
			localPath := resolveLocalPath(workingDir, spec)
			if !strings.HasSuffix(localPath, ".jar") {
				fmt.Fprintf(stderr, "moka add: local processor %s must be a .jar file\n", spec)
				return 1
			}
			if _, err := os.Stat(localPath); err != nil {
				fmt.Fprintf(stderr, "moka add: %v\n", err)
				return 1
			}
			if alias == "" {
				alias = strings.TrimSuffix(filepath.Base(localPath), ".jar")
			}
			manifest.Processors[alias] = spec
			section, entryKey, entryValue = "processors", alias, spec
			addedLabel = "processor " + alias + " -> " + spec
		} else {
			mavenCoord, err := parseMavenCoord(spec)
			if err != nil {
				fmt.Fprintf(stderr, "moka add: %v\n", err)
				return 1
			}
			if err := checkProcessorSupported(mavenCoord); err != nil {
				fmt.Fprintf(stderr, "moka add: %v\n", err)
				return 1
			}
			manifest.Processors[mavenCoord.GA()] = mavenCoord.Version
			section, entryKey, entryValue = "processors", mavenCoord.GA(), mavenCoord.Version
			addedLabel = "processor " + mavenCoord.String()
		}
	} else {
		depsMapPtr := &manifest.Dependencies
		mavenMapPtr := &manifest.Maven
		depsSection, mavenSection, labelPrefix := "dependencies", "maven", ""
		if asTest {
			depsMapPtr = &manifest.Test.Dependencies
			mavenMapPtr = &manifest.Test.Maven
			depsSection, mavenSection, labelPrefix = "test.dependencies", "test.maven", "test "
		}

		switch {
		case isLocalDepSpec(workingDir, spec):
			localPath := resolveLocalPath(workingDir, spec)
			if _, err := os.Stat(localPath); err != nil {
				fmt.Fprintf(stderr, "moka add: %v\n", err)
				return 1
			}
			if alias == "" {
				if isExistingDir(localPath) {
					if subManifest, ok, _ := loadManifest(localPath); ok && subManifest.Name != "" {
						alias = subManifest.Name
					}
				}
				if alias == "" {
					alias = strings.TrimSuffix(filepath.Base(localPath), ".jar")
				}
			}
			if *depsMapPtr == nil {
				*depsMapPtr = make(map[string]string)
			}
			(*depsMapPtr)[alias] = spec
			section, entryKey, entryValue = depsSection, alias, spec
			addedLabel = labelPrefix + alias + " -> " + spec

		case looksLikeMavenSpec(spec):
			mavenCoord, err := parseMavenCoord(spec)
			if err != nil {
				fmt.Fprintf(stderr, "moka add: %v\n", err)
				return 1
			}
			if *mavenMapPtr == nil {
				*mavenMapPtr = make(map[string]string)
			}
			(*mavenMapPtr)[mavenCoord.GA()] = mavenCoord.Version
			section, entryKey, entryValue = mavenSection, mavenCoord.GA(), mavenCoord.Version
			addedLabel = labelPrefix + mavenCoord.String()

		default:
			gitSpec, err := parseGitSpec(spec)
			if err != nil {
				fmt.Fprintf(stderr, "moka add: %v\n", err)
				return 1
			}
			if alias == "" {
				alias = strings.TrimSuffix(filepath.Base(normalizeGitRepoKey(gitSpec.URL)), ".git")
			}
			if *depsMapPtr == nil {
				*depsMapPtr = make(map[string]string)
			}
			(*depsMapPtr)[alias] = spec
			section, entryKey, entryValue = depsSection, alias, spec
			addedLabel = labelPrefix + alias + " -> " + spec
		}
	}

	if err := upsertManifestEntry(workingDir, section, entryKey, entryValue); err != nil {
		fmt.Fprintf(stderr, "moka add: %v\n", err)
		return 1
	}

	cacheDir, jdk, err := resolveToolchain()
	if err != nil {
		restore()
		fmt.Fprintf(stderr, "moka add: %v\n", err)
		return 1
	}

	options := CompileOptions{Release: manifest.javacRelease()}
	deps, err := resolveProjectDeps(jdk, cacheDir, workingDir, manifest, options, true)
	if err != nil {
		restore()
		fmt.Fprintf(stderr, "moka add: %v\n", err)
		return 1
	}

	allDeps := deps.AllEntries()
	fmt.Fprintf(stdout, "added %s (%d resolved dependencies, %d using java.lang.reflect)\n", addedLabel, len(allDeps), countReflectionDeps(allDeps))
	return 0
}

func looksLikeMavenSpec(spec string) bool {
	if strings.HasPrefix(spec, "maven:") {
		return true
	}
	if strings.Contains(spec, "://") || strings.Contains(spec, "@") || strings.Contains(spec, "/") {
		return false
	}
	return strings.Count(spec, ":") == 2
}

func cmdSync(args []string, stdout, stderr io.Writer) int {
	flagSet := commandFlags("sync", stderr)
	if err := flagSet.Parse(reorderFlags(args)); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}
	if flagSet.NArg() > 1 {
		fmt.Fprintln(stderr, "moka sync: expected at most one directory")
		return 2
	}
	projectDir := "."
	if flagSet.NArg() == 1 {
		projectDir = flagSet.Arg(0)
	}

	manifest, exists, err := loadManifest(projectDir)
	if err != nil {
		fmt.Fprintf(stderr, "moka sync: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintln(stderr, "moka sync: no moka.toml found")
		return 1
	}

	cacheDir, jdk, err := resolveToolchain()
	if err != nil {
		fmt.Fprintf(stderr, "moka sync: %v\n", err)
		return 1
	}

	options := CompileOptions{Release: manifest.javacRelease()}
	deps, err := resolveProjectDeps(jdk, cacheDir, projectDir, manifest, options, true)
	if err != nil {
		fmt.Fprintf(stderr, "moka sync: %v\n", err)
		return 1
	}

	allDeps := deps.AllEntries()
	fmt.Fprintf(stdout, "synced %d dependencies (%d using java.lang.reflect)\n", len(allDeps), countReflectionDeps(allDeps))
	return 0
}

func cmdDeps(args []string, stdout, stderr io.Writer) int {
	flagSet := commandFlags("deps", stderr)
	var asJSON bool
	flagSet.BoolVar(&asJSON, "json", false, "output dependencies as JSON")

	if err := flagSet.Parse(reorderFlags(args)); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}
	if flagSet.NArg() > 1 {
		fmt.Fprintln(stderr, "moka deps: expected at most one directory")
		return 2
	}
	projectDir := "."
	if flagSet.NArg() == 1 {
		projectDir = flagSet.Arg(0)
	}

	manifest, exists, err := loadManifest(projectDir)
	if err != nil {
		fmt.Fprintf(stderr, "moka deps: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintln(stderr, "moka deps: no moka.toml found")
		return 1
	}

	cacheDir, jdk, err := resolveToolchain()
	if err != nil {
		fmt.Fprintf(stderr, "moka deps: %v\n", err)
		return 1
	}

	options := CompileOptions{Release: manifest.javacRelease()}
	deps, err := resolveProjectDeps(jdk, cacheDir, projectDir, manifest, options, false)
	if err != nil {
		fmt.Fprintf(stderr, "moka deps: %v\n", err)
		return 1
	}

	allDeps := deps.AllEntries()
	if asJSON {
		type depJSON struct {
			Kind           string `json:"kind"`
			Name           string `json:"name"`
			Spec           string `json:"spec"`
			UsesReflection bool   `json:"uses_reflection"`
		}
		items := make([]depJSON, len(allDeps))
		for i, entry := range allDeps {
			items[i] = depJSON{
				Kind:           entry.Kind,
				Name:           entry.Name,
				Spec:           entry.Spec,
				UsesReflection: entry.UsesReflection,
			}
		}
		encoded, err := json.MarshalIndent(items, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "moka deps: encode json: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(encoded))
		return 0
	}

	if len(allDeps) == 0 {
		fmt.Fprintln(stdout, "no dependencies")
		return 0
	}

	for _, entry := range allDeps {
		reflectionLabel := "no"
		if entry.UsesReflection {
			reflectionLabel = "yes"
		}
		fmt.Fprintf(stdout, "%-10s %-40s reflection=%-3s %s\n", entry.Kind, entry.Name, reflectionLabel, entry.Spec)
	}
	return 0
}

func cmdDaemon(args []string, stdout, stderr io.Writer) int {
	flagSet := commandFlags("daemon", stderr)
	if err := flagSet.Parse(args); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}
	if flagSet.NArg() != 1 {
		fmt.Fprintln(stderr, "moka daemon: expected start, stop, or status")
		return 2
	}

	cacheDir, jdk, err := resolveToolchain()
	if err != nil {
		fmt.Fprintf(stderr, "moka daemon: %v\n", err)
		return 1
	}

	switch flagSet.Arg(0) {
	case "status":
		status := getDaemonStatus(jdk, cacheDir)
		if status.Running {
			fmt.Fprintf(stdout, "running (pid=%d, jdk=%s, socket=%s)\n", status.PID, status.JDKVersion, status.SocketPath)
		} else {
			fmt.Fprintf(stdout, "stopped (jdk=%s, socket=%s)\n", status.JDKVersion, status.SocketPath)
		}
		return 0
	case "start":
		socketPath, err := ensureDaemonRunning(jdk, cacheDir)
		if err != nil {
			fmt.Fprintf(stderr, "moka daemon start: %v\n", err)
			return 1
		}
		status := getDaemonStatus(jdk, cacheDir)
		fmt.Fprintf(stdout, "started (pid=%d, jdk=%s, socket=%s)\n", status.PID, status.JDKVersion, socketPath)
		return 0
	case "stop":
		stopped, err := stopDaemon(jdk, cacheDir)
		if err != nil {
			fmt.Fprintf(stderr, "moka daemon stop: %v\n", err)
			return 1
		}
		if stopped {
			fmt.Fprintln(stdout, "stopped")
		} else {
			fmt.Fprintln(stdout, "not running")
		}
		return 0
	default:
		fmt.Fprintf(stderr, "moka daemon: unknown action %q (expected start, stop, or status)\n", flagSet.Arg(0))
		return 2
	}
}

func cmdClean(args []string, stdout, stderr io.Writer) int {
	flagSet := commandFlags("clean", stderr)
	var cleanAllProjects, cleanAll bool
	flagSet.BoolVar(&cleanAllProjects, "all-projects", false, "remove the build outputs of every project on this machine and stop the compiler worker")
	flagSet.BoolVar(&cleanAll, "all", false, "like --all-projects, and also remove the downloaded dependencies")
	if err := flagSet.Parse(reorderFlags(args)); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}
	if !cleanAllProjects && !cleanAll {
		if flagSet.NArg() > 1 {
			fmt.Fprintln(stderr, "moka clean: expected at most one project directory")
			return 2
		}
		projectDir := "."
		if flagSet.NArg() == 1 {
			projectDir = flagSet.Arg(0)
		}
		return cleanProject(projectDir, stdout, stderr)
	}
	if flagSet.NArg() != 0 {
		fmt.Fprintln(stderr, "moka clean: --all-projects and --all take no directory")
		return 2
	}
	cacheDir, err := resolveCacheDir()
	if err != nil {
		fmt.Fprintf(stderr, "moka clean: %v\n", err)
		return 1
	}
	workerStopped := false
	if jdk, err := detectJDK(); err == nil {
		workerStopped, _ = stopDaemon(jdk, cacheDir)
	}
	subdirs := []string{"builds", "incremental", "worker", "tmp"}
	removed := "build outputs"
	if cleanAll {
		subdirs = append(subdirs, "deps")
		removed = "build outputs and downloaded dependencies"
	}
	for _, subdir := range subdirs {
		if err := os.RemoveAll(filepath.Join(cacheDir, subdir)); err != nil {
			fmt.Fprintf(stderr, "moka clean: remove %s: %v\n", subdir, err)
			return 1
		}
	}
	fmt.Fprintf(stdout, "removed the %s of every project on this machine from %s\n", removed, cacheDir)
	if workerStopped {
		fmt.Fprintln(stdout, "stopped the compiler worker")
	}
	return 0
}

func cleanProject(projectDir string, stdout, stderr io.Writer) int {
	absProjectDir, err := filepath.Abs(projectDir)
	if err != nil {
		fmt.Fprintf(stderr, "moka clean: %v\n", err)
		return 1
	}
	if _, err := os.Stat(filepath.Join(absProjectDir, manifestFileName)); err != nil {
		fmt.Fprintf(stderr, "moka clean: %s is not a project (no %s); to remove the build outputs of every project, run `moka clean --all-projects`\n", absProjectDir, manifestFileName)
		return 2
	}
	cacheDir, jdk, err := resolveToolchain()
	if err != nil {
		fmt.Fprintf(stderr, "moka clean: %v\n", err)
		return 1
	}
	mainSources, label, hasMain, err := collectMainSourcesIfPresent(absProjectDir)
	if err != nil {
		fmt.Fprintf(stderr, "moka clean: %v\n", err)
		return 1
	}
	testSources, hasTest, err := collectTestSources(absProjectDir)
	if err != nil {
		fmt.Fprintf(stderr, "moka clean: %v\n", err)
		return 1
	}

	discard := func(keys compileKeys) bool {
		lastBuild, hadState := loadIncState(cacheDir, keys.scopeKey)
		if hadState {
			_ = os.Remove(incStatePath(cacheDir, keys.scopeKey))
			discardCacheEntry(cacheDir, buildCacheEntryDir(cacheDir, lastBuild.BuildKey))
		}
		return discardCacheEntry(cacheDir, keys.entryDir) || hadState
	}
	var removedMain, removedTest bool
	for _, enablePreview := range []bool{false, true} {
		options := CompileOptions{EnablePreview: enablePreview, KeysOnly: true}
		_, deps, _, err := loadProjectDeps(jdk, cacheDir, absProjectDir, &options, nil)
		if errors.Is(err, errDepsNotPrepared) {
			break
		}
		if err != nil {
			fmt.Fprintf(stderr, "moka clean: %v\n", err)
			return 1
		}
		var mainKeys compileKeys
		if hasMain {
			mainKeys = computeCompileKeys(jdk, cacheDir, label, mainSources, options, deps.BuildInputs())
			removedMain = discard(mainKeys) || removedMain
		}
		if hasTest {
			testInputs := testBuildInputs(deps, hasMain, filepath.Join(mainKeys.entryDir, "classes"), mainKeys.buildKey)
			removedTest = discard(computeCompileKeys(jdk, cacheDir, testCompileLabel(label), testSources, options, testInputs)) || removedTest
		}
	}
	var removed []string
	if removedMain {
		removed = append(removed, "main")
	}
	if removedTest {
		removed = append(removed, "test")
	}
	if len(removed) == 0 {
		fmt.Fprintf(stdout, "nothing to remove for the current sources of %s; `moka clean --all-projects` removes every build output\n", absProjectDir)
		return 0
	}
	fmt.Fprintf(stdout, "removed the %s build outputs of %s\n", strings.Join(removed, " and "), absProjectDir)
	return 0
}

func cmdVersion(args []string, stdout, stderr io.Writer) int {
	flagSet := commandFlags("version", stderr)
	if err := flagSet.Parse(args); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}
	if flagSet.NArg() != 0 {
		fmt.Fprintln(stderr, "moka version: unexpected arguments")
		return 2
	}
	jdk, err := detectJDK()
	if err != nil {
		fmt.Fprintf(stdout, "moka %s (no JDK detected; run `moka setup`)\n", mokaVersion)
		return 0
	}
	printVersion(stdout, jdk)
	return 0
}

func printVersion(stdout io.Writer, jdk JDK) {
	source := "managed"
	if hasJavaOverride() {
		source = "MOKA_JAVA_HOME"
	}
	fmt.Fprintf(stdout, "moka %s (jdk %s at %s, %s)\n", mokaVersion, jdk.Version, jdk.Home, source)
}

func execJava(javaBin string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cmd := exec.Command(javaBin, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return 1, err
	}

	signalCh := make(chan os.Signal, 2)
	signal.Notify(signalCh, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case receivedSignal := <-signalCh:
				if cmd.Process != nil {
					_ = cmd.Process.Signal(receivedSignal)
				}
			case <-done:
				return
			}
		}
	}()

	err := cmd.Wait()
	close(done)
	signal.Stop(signalCh)

	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	return 1, err
}

func formatMergedProperties[V any](propsMap map[string]V, format func(V) string) []byte {
	var builder strings.Builder
	for _, key := range slices.Sorted(maps.Keys(propsMap)) {
		builder.WriteString(key)
		builder.WriteByte('=')
		builder.WriteString(format(propsMap[key]))
		builder.WriteByte('\n')
	}
	return []byte(builder.String())
}

// readFilesParallel reads paths with up to 8 workers and returns their contents in path order.
func readFilesParallel(paths []string) ([][]byte, error) {
	contents := make([][]byte, len(paths))
	errs := make([]error, len(paths))
	var next atomic.Int64
	var waitGroup sync.WaitGroup
	for range min(8, len(paths)) {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			for {
				index := int(next.Add(1)) - 1
				if index >= len(paths) {
					return
				}
				contents[index], errs[index] = os.ReadFile(paths[index])
			}
		}()
	}
	waitGroup.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return contents, nil
}

func writeFatJar(jarPath, classesDir, resourcesDir string, depClasspaths []string, mainClass string, nativeAccess bool) error {
	if err := os.MkdirAll(filepath.Dir(jarPath), 0o755); err != nil {
		return err
	}

	appEntries := make(map[string][]byte)
	lineLists := make(map[string][]string)
	lineSeen := make(map[string]map[string]bool)
	commaProps := make(map[string]map[string][]string)
	commaSeen := make(map[string]map[string]map[string]bool)
	plainProps := make(map[string]map[string]string)
	hasMultiRelease := false

	recordMetadata := func(name string, data []byte) bool {
		if isLineMergedMetadata(name) {
			if lineSeen[name] == nil {
				lineSeen[name] = make(map[string]bool)
			}
			for _, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				if !lineSeen[name][line] {
					lineSeen[name][line] = true
					lineLists[name] = append(lineLists[name], line)
				}
			}
			return true
		}
		if isCommaMergedProperties(name) {
			if commaProps[name] == nil {
				commaProps[name] = make(map[string][]string)
				commaSeen[name] = make(map[string]map[string]bool)
			}
			for _, prop := range parseJavaProperties(data) {
				if commaSeen[name][prop.Key] == nil {
					commaSeen[name][prop.Key] = make(map[string]bool)
				}
				for _, part := range strings.Split(prop.Value, ",") {
					value := strings.TrimSpace(part)
					if value == "" || commaSeen[name][prop.Key][value] {
						continue
					}
					commaSeen[name][prop.Key][value] = true
					commaProps[name][prop.Key] = append(commaProps[name][prop.Key], value)
				}
			}
			return true
		}
		if isPlainMergedProperties(name) {
			if plainProps[name] == nil {
				plainProps[name] = make(map[string]string)
			}
			for _, prop := range parseJavaProperties(data) {
				if _, exists := plainProps[name][prop.Key]; !exists {
					plainProps[name][prop.Key] = prop.Value
				}
			}
			return true
		}
		return false
	}

	isMergedMetadata := func(name string) bool {
		return isLineMergedMetadata(name) || isCommaMergedProperties(name) || isPlainMergedProperties(name)
	}

	// addDir reads the files in parallel, then records them in walk order so the JAR stays deterministic.
	addDir := func(dir string, isDep bool) error {
		var names, paths []string
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			relPath, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			name := filepath.ToSlash(relPath)
			if name == "" || strings.HasSuffix(name, "/") || isIgnoredJarEntry(name, isDep) {
				return nil
			}
			names = append(names, name)
			paths = append(paths, path)
			return nil
		})
		if err != nil {
			return err
		}
		contents, err := readFilesParallel(paths)
		if err != nil {
			return err
		}
		for i, name := range names {
			raw := contents[i]
			if recordMetadata(name, raw) {
				continue
			}
			if strings.HasPrefix(name, "META-INF/versions/") {
				hasMultiRelease = true
			}
			if _, exists := appEntries[name]; !exists {
				appEntries[name] = raw
			}
		}
		return nil
	}

	scanDepJarMetadata := func(path string) error {
		zipReader, err := zip.OpenReader(path)
		if err != nil {
			return err
		}
		defer zipReader.Close()
		for _, zipFile := range zipReader.File {
			if zipFile.FileInfo().IsDir() {
				continue
			}
			name := filepath.ToSlash(strings.TrimPrefix(zipFile.Name, "./"))
			if name == "" || strings.HasSuffix(name, "/") || isIgnoredJarEntry(name, true) {
				continue
			}
			if strings.HasPrefix(name, "META-INF/versions/") {
				hasMultiRelease = true
			}
			if !isMergedMetadata(name) {
				continue
			}
			readCloser, err := zipFile.Open()
			if err != nil {
				return err
			}
			raw, err := io.ReadAll(readCloser)
			_ = readCloser.Close()
			if err != nil {
				return err
			}
			recordMetadata(name, raw)
		}
		return nil
	}

	if err := addDir(classesDir, false); err != nil {
		return err
	}
	if resourcesDir != "" {
		if err := addDir(resourcesDir, false); err != nil {
			return err
		}
	}

	var depJars []string
	for _, classpath := range depClasspaths {
		statInfo, err := os.Stat(classpath)
		if err != nil {
			return err
		}
		if statInfo.IsDir() {
			if err := addDir(classpath, true); err != nil {
				return err
			}
		} else if strings.HasSuffix(classpath, ".jar") {
			depJars = append(depJars, classpath)
			if err := scanDepJarMetadata(classpath); err != nil {
				return err
			}
		}
	}

	mergedMeta := make(map[string][]byte)
	for metaName, lines := range lineLists {
		mergedMeta[metaName] = []byte(strings.Join(lines, "\n") + "\n")
	}
	for metaName, propsMap := range commaProps {
		mergedMeta[metaName] = formatMergedProperties(propsMap, func(values []string) string {
			return strings.Join(values, ",")
		})
	}
	for metaName, propsMap := range plainProps {
		mergedMeta[metaName] = formatMergedProperties(propsMap, func(value string) string {
			return value
		})
	}

	tempFile, err := os.CreateTemp(filepath.Dir(jarPath), ".moka-jar-*.tmp")
	if err != nil {
		return err
	}
	tempPath := tempFile.Name()
	success := false
	defer func() {
		if !success {
			_ = tempFile.Close()
			_ = os.Remove(tempPath)
		}
	}()

	bufWriter := bufio.NewWriterSize(tempFile, 256*1024)
	zipWriter := zip.NewWriter(bufWriter)
	writtenDirs := make(map[string]bool)
	writtenFiles := make(map[string]bool)

	ensureParentDirs := func(entryName string) error {
		for offset := 0; ; {
			slashIndex := strings.IndexByte(entryName[offset:], '/')
			if slashIndex < 0 {
				return nil
			}
			dirName := entryName[:offset+slashIndex+1]
			offset += slashIndex + 1
			if dirName == "/" || writtenDirs[dirName] {
				continue
			}
			writtenDirs[dirName] = true
			dirHeader := &zip.FileHeader{
				Name:   dirName,
				Method: zip.Store,
			}
			dirHeader.SetMode(0o755 | os.ModeDir)
			if _, err := zipWriter.CreateHeader(dirHeader); err != nil {
				return err
			}
		}
	}

	writeStoredFile := func(name string, data []byte) error {
		if writtenFiles[name] {
			return nil
		}
		writtenFiles[name] = true
		if err := ensureParentDirs(name); err != nil {
			return err
		}
		header := &zip.FileHeader{
			Name:   name,
			Method: zip.Store,
		}
		entryWriter, err := zipWriter.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = entryWriter.Write(data)
		return err
	}

	var manifest strings.Builder
	manifest.WriteString("Manifest-Version: 1.0\r\n")
	manifest.WriteString("Created-By: moka " + mokaVersion + "\r\n")
	if hasMultiRelease {
		manifest.WriteString("Multi-Release: true\r\n")
	}
	if mainClass != "" {
		manifest.WriteString(formatManifestAttr("Main-Class", mainClass))
	}
	if nativeAccess {
		manifest.WriteString(formatManifestAttr("Enable-Native-Access", "ALL-UNNAMED"))
	}
	manifest.WriteString("\r\n")
	if err := writeStoredFile("META-INF/MANIFEST.MF", []byte(manifest.String())); err != nil {
		return err
	}

	for _, name := range slices.Sorted(maps.Keys(appEntries)) {
		if err := writeStoredFile(name, appEntries[name]); err != nil {
			return err
		}
	}

	for _, depJar := range depJars {
		err := func() error {
			zipReader, err := zip.OpenReader(depJar)
			if err != nil {
				return err
			}
			defer zipReader.Close()
			for _, zipFile := range zipReader.File {
				if zipFile.FileInfo().IsDir() {
					continue
				}
				name := filepath.ToSlash(strings.TrimPrefix(zipFile.Name, "./"))
				if name == "" || strings.HasSuffix(name, "/") || isIgnoredJarEntry(name, true) || isMergedMetadata(name) {
					continue
				}
				if writtenFiles[name] {
					continue
				}
				writtenFiles[name] = true
				if err := ensureParentDirs(name); err != nil {
					return err
				}
				if zipFile.Name == name {
					if err := zipWriter.Copy(zipFile); err != nil {
						return err
					}
					continue
				}
				readCloser, err := zipFile.Open()
				if err != nil {
					return err
				}
				raw, err := io.ReadAll(readCloser)
				_ = readCloser.Close()
				if err != nil {
					return err
				}
				header := &zip.FileHeader{
					Name:   name,
					Method: zip.Deflate,
				}
				entryWriter, err := zipWriter.CreateHeader(header)
				if err != nil {
					return err
				}
				if _, err := entryWriter.Write(raw); err != nil {
					return err
				}
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}

	for _, name := range slices.Sorted(maps.Keys(mergedMeta)) {
		if err := writeStoredFile(name, mergedMeta[name]); err != nil {
			return err
		}
	}

	if err := zipWriter.Close(); err != nil {
		return err
	}
	if err := bufWriter.Flush(); err != nil {
		return err
	}
	if err := tempFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, jarPath); err != nil {
		return err
	}
	success = true
	return nil
}

func isLineMergedMetadata(name string) bool {
	if strings.HasPrefix(name, "META-INF/services/") && len(name) > len("META-INF/services/") {
		return true
	}
	if strings.HasPrefix(name, "META-INF/spring/") && strings.HasSuffix(name, ".imports") {
		return true
	}
	return false
}

func isCommaMergedProperties(name string) bool {
	return name == "META-INF/spring.factories" || name == "META-INF/spring/aot.factories"
}

func isPlainMergedProperties(name string) bool {
	if name == "META-INF/spring.handlers" || name == "META-INF/spring.schemas" || name == "META-INF/spring.tooling" {
		return true
	}
	return strings.HasPrefix(name, "META-INF/spring/") && strings.HasSuffix(name, ".replacements")
}

type propEntry struct {
	Key   string
	Value string
}

func parseJavaProperties(data []byte) []propEntry {
	rawLines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	var logicalLines []string
	var currentLine strings.Builder
	continuing := false
	for _, line := range rawLines {
		if continuing {
			line = strings.TrimLeft(line, " \t\f")
		} else {
			trimmed := strings.TrimLeft(line, " \t\f")
			if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "!") {
				continue
			}
			line = trimmed
		}
		if hasTrailingOddBackslashes(line) {
			currentLine.WriteString(line[:len(line)-1])
			continuing = true
			continue
		}
		currentLine.WriteString(line)
		logicalLines = append(logicalLines, currentLine.String())
		currentLine.Reset()
		continuing = false
	}
	if currentLine.Len() > 0 {
		logicalLines = append(logicalLines, currentLine.String())
	}

	entries := make([]propEntry, 0, len(logicalLines))
	for _, line := range logicalLines {
		separatorIndex := findPropSeparator(line)
		if separatorIndex < 0 {
			key := strings.TrimSpace(line)
			if key != "" {
				entries = append(entries, propEntry{Key: key})
			}
			continue
		}
		key := strings.TrimSpace(line[:separatorIndex])
		value := strings.TrimSpace(line[separatorIndex+1:])
		if key != "" {
			entries = append(entries, propEntry{Key: key, Value: value})
		}
	}
	return entries
}

func hasTrailingOddBackslashes(line string) bool {
	count := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		count++
	}
	return count%2 == 1
}

func findPropSeparator(line string) int {
	for i := 0; i < len(line); i++ {
		if line[i] == '\\' {
			i++
			continue
		}
		if line[i] == '=' || line[i] == ':' {
			return i
		}
	}
	return -1
}

func isIgnoredJarEntry(name string, isDep bool) bool {
	upper := strings.ToUpper(name)
	if upper == "META-INF/MANIFEST.MF" || upper == "META-INF/INDEX.LIST" {
		return true
	}
	if strings.HasPrefix(upper, "META-INF/") {
		if strings.HasSuffix(upper, ".SF") || strings.HasSuffix(upper, ".DSA") || strings.HasSuffix(upper, ".RSA") || strings.HasSuffix(upper, ".EC") {
			return true
		}
	}
	if isDep && (name == "module-info.class" || (strings.HasPrefix(name, "META-INF/versions/") && strings.HasSuffix(name, "/module-info.class"))) {
		return true
	}
	return false
}

func formatManifestAttr(key, value string) string {
	line := key + ": " + value
	if len(line) <= 72 {
		return line + "\r\n"
	}
	var builder strings.Builder
	builder.WriteString(line[:72])
	builder.WriteString("\r\n")
	remaining := line[72:]
	for len(remaining) > 71 {
		builder.WriteByte(' ')
		builder.WriteString(remaining[:71])
		builder.WriteString("\r\n")
		remaining = remaining[71:]
	}
	if len(remaining) > 0 {
		builder.WriteByte(' ')
		builder.WriteString(remaining)
		builder.WriteString("\r\n")
	}
	return builder.String()
}

func copyClassesDir(srcDir, dstDir string) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	var jobs []copyJob
	err := filepath.WalkDir(srcDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relPath, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}
		target := filepath.Join(dstDir, relPath)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		jobs = append(jobs, copyJob{src: path, dst: target})
		return nil
	})
	if err != nil {
		return err
	}
	return runCopyJobsParallel(jobs)
}

func printCompileError(stderr io.Writer, subcommand string, err error) {
	var compileErr *CompileError
	if errors.As(err, &compileErr) {
		fmt.Fprintln(stderr, compileErr.Error())
		return
	}
	fmt.Fprintf(stderr, "moka %s: %v\n", subcommand, err)
}

func compileModeLabel(result CompileResult) string {
	mode := "direct"
	if result.CacheHit {
		mode = "cached"
	} else if result.UsedWorker {
		mode = "worker"
	}
	if result.Incremental && result.FileCount > 1 {
		return fmt.Sprintf("%s-inc, %d/%d files", mode, result.CompiledFiles, result.FileCount)
	}
	if result.FileCount > 1 {
		return fmt.Sprintf("%s, %d files", mode, result.FileCount)
	}
	return mode
}

func formatDuration(duration time.Duration) string {
	if duration < time.Millisecond {
		return fmt.Sprintf("%.2fms", float64(duration.Microseconds())/1000.0)
	}
	return fmt.Sprintf("%.1fms", float64(duration.Microseconds())/1000.0)
}
