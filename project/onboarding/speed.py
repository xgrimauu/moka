"""Serial JDK 25 comparison. CLI paths are checkouts with cli/moka or binaries."""

import argparse
import json
import os
import shutil
import signal
import subprocess
from contextlib import ExitStack, closing, contextmanager, suppress
from http.client import HTTPConnection
from pathlib import Path
from statistics import median, quantiles
from tempfile import TemporaryDirectory
from time import perf_counter
from zipfile import ZipFile


BASIC = """public class Main {
    static int value() { return %d; }
    public static void main(String[] args) { System.out.println(value()); }
}
"""
SERVICE = """import web.HttpApp;
import web.MokaServer;
import web.Response;
import web.Routes;
import web.ServerConfig;

public class Main {
    %s
    static HttpApp app() {
        var config = ServerConfig.defaults(%s).withHost("127.0.0.1").withPort(0);
        return HttpApp.of(config, Routes.of(%s));
    }
    public static void main(String[] args) throws Exception {
        System.out.println(MokaServer.start(app()).port());
    }
}
"""
WEB = '[dependencies]\nmoka-web = "../lib"\n'
JACKSON = '[maven]\n"com.fasterxml.jackson.core:jackson-databind" = "2.20.1"\n'
JSON_TEST = r'''
    var app = Main.app();
    var json = "{\"name\":\"moka\",\"count\":42}";
    var response = app.handle(web.Request.post("/").withJsonBody(json));
    assert response.status() == 200;
    var body = ((web.Response.Json) response).body();
    assert new Main.Echo("moka", 42).equals(body);
    var bytes = app.config().jsonCodec().write(body);
    assert java.util.Arrays.equals(bytes, json.getBytes(java.nio.charset.StandardCharsets.UTF_8));
'''


def project(path, source, deps, check):
    (path / "src/main").mkdir(parents=True)
    (path / "moka.toml").write_text('name = "toy"\njava = 25\nmain = "Main"\n' + deps)
    (path / "src/main/Main.java").write_text(source)
    (path / "src/test").mkdir()
    (path / "src/test/ToyTest.java").write_text(
        'class ToyTest { void testApp() { %s } }\n' % check)


def fixtures(root, web, codec):
    shutil.copytree(web / "src/main", root / "lib/src/main")
    shutil.copyfile(web / "moka.toml", root / "lib/moka.toml")
    project(root / "basic", BASIC % 0, "", "assert Main.value() == 0;")
    get = 'Routes.get("/", req -> Response.text(200, "ok"))'
    project(root / "web", SERVICE % ("", "", get), WEB,
            'assert Main.app().handle(web.Request.get("/")).status() == 200;')
    post = 'Routes.post("/", req -> Response.ok(req.body(Echo.class)))'
    source = SERVICE % ("public record Echo(String name, int count) {}",
                        "new api.JacksonCodec()" if codec else "", post)
    project(root / "json", source, WEB + (JACKSON if codec else ""), JSON_TEST)
    if codec:
        api = root / "json/src/main/api"
        api.mkdir()
        shutil.copyfile(codec, api / "JacksonCodec.java")


def expired(signum, frame):
    raise TimeoutError("benchmark subprocess exceeded its deadline")


@contextmanager
def child(args, cwd, env, seconds, *, disposable=False):
    proc = subprocess.Popen(args, cwd=cwd, env=env, stdout=subprocess.PIPE,
                            stdin=subprocess.DEVNULL, start_new_session=True)
    try:
        signal.alarm(seconds)  # Covers port announcement, HTTP reads and CLI descendants.
        yield proc
    finally:
        signal.alarm(0)
        proc.stdout.close()
        if proc.returncode is None:
            with suppress(ProcessLookupError):
                os.killpg(proc.pid, signal.SIGKILL if disposable else signal.SIGTERM)
            try:
                proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait(timeout=2)


def java_command(env):
    home = env.get("MOKA_JAVA_HOME") or env.get("JAVA_HOME")
    return Path(home) / "bin/java" if home else "java"


def http(path, env, echo):
    expected = {"name": "moka", "count": 42} if echo else b"ok"
    payload = json.dumps(expected).encode() if echo else None
    mime = "application/json" if echo else "text/plain"
    # Keep delayed TCP acknowledgments from dominating tiny keep-alive responses.
    args = [java_command(env), "-Dsun.net.httpserver.nodelay=true", "-jar", "toy.jar"]
    start = perf_counter()
    # This fixture has no persistent state. Reap it immediately after the final
    # response instead of timing a JVM shutdown grace period between samples.
    with child(args, path, env, 15, disposable=True) as proc:
        port = int(proc.stdout.readline())  # No readiness request before the first hit.
        with closing(HTTPConnection("127.0.0.1", port, timeout=3)) as conn:
            def request(since):
                if echo:
                    conn.request("POST", "/", payload, {"Content-Type": mime})
                else:
                    conn.request("GET", "/")
                response = conn.getresponse()
                body = response.read()
                elapsed = perf_counter() - since
                if (response.status != 200 or response.headers.get_content_type() != mime
                        or (json.loads(body) if echo else body) != expected):
                    raise RuntimeError(f"{path}: HTTP {response.status}: {body!r}")
                return elapsed

            first = request(start)
            if not echo:
                return {"web JAR to GET": first}
            for _ in range(100):
                request(perf_counter())
            warm = median(request(perf_counter()) for _ in range(101))
            return {"JSON JAR to POST": first, "JSON warm POST": warm}


class Version:
    def __init__(self, root, cli, web, codec, cleanup, *, env=None):
        self.root = root
        self.cli = (cli / "cli/moka" if cli.is_dir() else cli).resolve(strict=True)
        self.env = dict(os.environ if env is None else env, HOME=str(root), TMPDIR=str(root),
                        MOKA_CACHE_DIR=str(root / "cache"), MOKA_DAEMON_IDLE_SECONDS="300")
        fixtures(root, web, codec)
        cleanup.callback(self.run, root, "daemon", "stop")
        self.run(root, "daemon", "start")

    def run(self, path, *args):
        jar = path / "toy.jar"
        if args[0] == "build":
            jar.unlink(missing_ok=True)  # A previous output must not satisfy this sample.
        start = perf_counter()
        with child([self.cli, *args], path, self.env, 120 if path.name == "json" else 30) as proc:
            output, _ = proc.communicate()
            elapsed = perf_counter() - start
            if proc.returncode:
                raise RuntimeError(f"{path}: {args} exited {proc.returncode}: {output!r}")
            if args[0] == "build":
                with ZipFile(jar) as artifact:
                    if (b"Main-Class: Main" not in artifact.read("META-INF/MANIFEST.MF").splitlines()
                            or not artifact.read("Main.class").startswith(b"\xca\xfe\xba\xbe")):
                        raise RuntimeError(f"{jar}: missing executable Main")
                    if path.name != "basic":
                        artifact.getinfo("web/MokaServer.class")
            if args[0] == "lint" and output.strip():
                raise RuntimeError(f"{path}: unexpected lint findings: {output!r}")
            if args[0] == "test" and b"PASS ToyTest#testApp " not in output:
                raise RuntimeError(f"{path}: missing test result: {output!r}")
            return elapsed

    def sample(self, app, task, index):
        if task == "new":
            with TemporaryDirectory(dir=self.root) as tmp:
                elapsed = self.run(Path(tmp), "new", "hello")
                hello = Path(tmp) / "hello"
                manifest = (hello / "moka.toml").read_text().splitlines()
                if (not {'name = "hello"', 'java = 25', 'main = "Main"'}.issubset(manifest)
                        or "Hello from hello!" not in (hello / "src/main/Main.java").read_text()
                        or not (hello / "src/test").is_dir()):
                    raise RuntimeError(f"{hello}: invalid scaffold")
                return {"new hello": elapsed}
        path = self.root / app
        if task == "fresh":
            # Recompile the app and local web sources, retaining downloaded Maven artifacts.
            return {f"{app} fresh build": self.run(path, "build", "--no-cache")}
        if task == "http":
            return http(path, self.env, app == "json")
        if task == "edit":
            # Never toggle between cached source hashes.
            expected = 1000 + index
            (path / "src/main/Main.java").write_text(BASIC % expected)
            elapsed = self.run(path, "build")
            # A structurally valid JAR can still contain the previous edit.
            # Execute it outside the build timer, including during warmup.
            with child([java_command(self.env), "-jar", "toy.jar"], path, self.env, 15) as proc:
                output, _ = proc.communicate()
                if proc.returncode or output.strip() != str(expected).encode():
                    raise RuntimeError(f"{path}: edited JAR expected {expected}, "
                                       f"got {output!r} (exit {proc.returncode})")
            return {"basic edit build": elapsed}
        return {f"{app} {task}": self.run(path, task)}


def compare(versions, samples, *, warmups=4, show_spread=False, evaluate=None):
    failed = False
    print(f"Median ms ({samples} pairs, {warmups} warmups)    baseline  candidate    change")
    for app, tasks in [("hello", ["new"]), ("basic", ["build", "test", "edit"]),
                       ("web", ["build", "fresh", "lint", "test", "http"]),
                       ("json", ["build", "fresh", "test", "http"])]:
        for task in tasks:
            results = {}
            for i in range(samples + warmups):
                for side in ((0, 1) if i % 2 == 0 else (1, 0)):
                    values = versions[side].sample(app, task, i)
                    if i >= warmups:
                        for label, seconds in values.items():
                            results.setdefault(label, ([], []))[side].append(seconds * 1000)
            if not results:
                raise RuntimeError(f"No measurements for {app} {task}")
            for label, pair in results.items():
                if any(len(side) != samples for side in pair):
                    raise RuntimeError(f"Incomplete measurements for {label}")
                base, candidate = map(median, pair)
                ratio = candidate / base
                slow = ratio > 1.15 if evaluate is None else not evaluate(label, base, candidate)
                failed |= slow
                print(f"{label:33} {base:9.3f} {candidate:10.3f} {ratio-1:+9.2%}"
                      + (" FAIL" if slow else ""), flush=True)
                if show_spread:
                    ranges = []
                    for side in pair:
                        low, _, high = quantiles(side, method="inclusive")
                        ranges.append(f"{low:.3f}–{high:.3f}")
                    print(f"  middle 50% (ms): baseline {ranges[0]}, candidate {ranges[1]}")
    return int(failed)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("base_moka", "base_web", "candidate_moka", "candidate_web"):
        parser.add_argument(name, type=Path)
    parser.add_argument("--codec", type=Path, default=Path(__file__).resolve().parents[3]
                        / "meals-api/src/main/api/JacksonCodec.java")
    parser.add_argument("--samples", type=int, default=12)
    args = parser.parse_args()
    if args.samples < 9:
        parser.error("--samples must be at least 9")
    signal.signal(signal.SIGALRM, expired)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with TemporaryDirectory() as tmp, ExitStack() as cleanup:
        base = Version(Path(tmp) / "a", args.base_moka, args.base_web, args.codec, cleanup)
        candidate = Version(Path(tmp) / "b", args.candidate_moka, args.candidate_web, None, cleanup)
        return compare([base, candidate], args.samples)


if __name__ == "__main__":
    raise SystemExit(main())
