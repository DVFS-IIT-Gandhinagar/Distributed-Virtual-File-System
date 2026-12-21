#!/usr/bin/env python3
"""Launch a disposable DVFS cluster and drive the real client REPL through a PTY.

    dvfs_verify.py up                     build, start mongo + metaserver + fileserver
    dvfs_verify.py doctor                 read-only: is this instance worth driving?
    dvfs_verify.py drive <journey>|all    run a mapped feature, write evidence
    dvfs_verify.py repl --user U [--root NAME] -- "cmd1" "cmd2" ...
    dvfs_verify.py down                   stop what `up` started, keep evidence

Everything lives in ~/.cache/dvfs-verify (override: DVFS_VERIFY_HOME). The
repository is only ever read.
"""
import argparse
import base64
import concurrent.futures as futures
import hashlib
import json
import os
import re
import shutil
import signal
import socket
import subprocess
import sys
import threading
import time
import traceback
import urllib.request
from pathlib import Path

WIN = os.name == "nt"
EXE = ".exe" if WIN else ""
HOME = Path(os.environ.get("DVFS_VERIFY_HOME") or Path.home() / ".cache" / "dvfs-verify")
REPO = Path(subprocess.run(["git", "-C", str(Path(__file__).resolve().parent), "rev-parse", "--show-toplevel"],
                           capture_output=True, text=True, check=True).stdout.strip())
MONGO_IMAGE = "mongo:7"
LABEL = "dvfs-verify"
CA_RE = re.compile(r"(const RootCAPEM = `)[^`]*(`)")


def say(msg):
    print(msg, flush=True)


def sh(*argv, **kw):
    p = subprocess.run([str(a) for a in argv], capture_output=True, text=True, encoding="utf-8", errors="replace", **kw)
    if p.returncode:
        raise RuntimeError(f"{' '.join(map(str, argv))}\nexit {p.returncode}\n{p.stdout}{p.stderr}")
    return p.stdout


class Fatal(Exception):
    """Waiting longer cannot help."""


def wait_for(what, fn, timeout=30, every=0.25):
    end, last = time.time() + timeout, None
    while time.time() < end:
        try:
            got = fn()
            if got:
                return got
        except Fatal:
            raise
        except Exception as e:  # not ready yet; reported if it never becomes ready
            last = e
        time.sleep(every)
    raise TimeoutError(f"timed out after {timeout}s waiting for {what}" + (f" (last error: {last})" if last else ""))


# --- build ------------------------------------------------------------------

def source_files():
    out = sh("git", "-C", REPO, "ls-files", "-co", "--exclude-standard", "-z", "--", "*.go", "go.mod", "go.sum")
    return sorted(f for f in out.split("\0") if f and (REPO / f).is_file())


def source_hash():
    h = hashlib.sha256()
    for f in source_files():
        h.update(f.encode() + b"\0" + (REPO / f).read_bytes() + b"\0")
    return h.hexdigest()[:16]


def build():
    """Build the working tree in a private copy, against a private Root CA.

    `make certs` is never run in the repository: it rewrites the production
    Root CA embedded in internal/client/ca.go.
    """
    certs = HOME / "certs"
    key = source_hash()
    target = HOME / "build" / key
    if (target / "ok").exists() and (certs / "server.key").exists():
        return key, "cached"
    src = HOME / "src"
    shutil.rmtree(src, ignore_errors=True)
    for f in source_files():
        (src / f).parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(REPO / f, src / f)
    if not (certs / "server.key").exists():
        say("  generating a private Root CA (first run only)")
        sh("go", "run", "scripts/gen-certs/main.go", "localhost", cwd=src)
        shutil.copytree(src / "certs", certs, dirs_exist_ok=True)
    ca_go = src / "internal" / "client" / "ca.go"
    pem = (certs / "ca.crt").read_text().strip()
    text, n = CA_RE.subn(lambda m: m[1] + pem + m[2], ca_go.read_text(encoding="utf-8"))
    if n != 1:
        raise RuntimeError("could not find RootCAPEM in internal/client/ca.go; update CA_RE")
    ca_go.write_text(text, encoding="utf-8")
    target.mkdir(parents=True, exist_ok=True)
    # use_google_auth is what `make build` ships.
    sh("go", "build", "-tags", "use_google_auth", "-o", str(target) + os.sep, "./cmd/...", cwd=src)
    (target / "ok").touch()
    return key, "built"


# --- processes --------------------------------------------------------------

def exe_of(pid):
    """Path of the running executable, or None if the pid is gone."""
    if WIN:
        import ctypes
        from ctypes import wintypes
        k = ctypes.WinDLL("kernel32", use_last_error=True)
        k.OpenProcess.restype = wintypes.HANDLE
        h = k.OpenProcess(0x1000, False, pid)
        if not h:
            return None
        h = wintypes.HANDLE(h)
        try:
            code = wintypes.DWORD()
            k.GetExitCodeProcess(h, ctypes.byref(code))
            if code.value != 259:  # STILL_ACTIVE
                return None
            buf, size = ctypes.create_unicode_buffer(1024), wintypes.DWORD(1024)
            return buf.value if k.QueryFullProcessImageNameW(h, 0, buf, ctypes.byref(size)) else None
        finally:
            k.CloseHandle(h)
    try:
        return os.readlink(f"/proc/{pid}/exe")
    except OSError:
        p = subprocess.run(["ps", "-o", "comm=", "-p", str(pid)], capture_output=True, text=True)
        return p.stdout.strip() or None


def alive(proc):
    exe = exe_of(proc["pid"])
    return bool(exe) and os.path.normcase(exe) == os.path.normcase(proc["argv"][0])


def start_proc(run, name):
    proc = run["procs"][name]
    env = {**os.environ, "DVFS_AUTH_MOCK": "true"}
    with open(Path(run["dir"]) / f"{name}.log", "ab") as log:
        kw = {"creationflags": 0x08000200} if WIN else {"start_new_session": True}  # no window, own group
        p = subprocess.Popen(proc["argv"], cwd=run["dir"], env=env, stdin=subprocess.DEVNULL,
                             stdout=log, stderr=log, **kw)
    proc["pid"] = p.pid
    save(run)


def stop_proc(run, name):
    proc = run["procs"][name]
    if proc.get("pid") and alive(proc):  # never signal a recycled pid
        os.kill(proc["pid"], signal.SIGTERM)
        wait_for(f"{name} to exit", lambda: not alive(proc), 10)


def port_open(port):
    with socket.socket() as s:
        s.settimeout(0.5)
        return s.connect_ex(("127.0.0.1", port)) == 0


def free_ports():
    """metaserver port, fileserver port. The fileserver also binds port-41000."""
    def free(p):
        with socket.socket() as s:
            try:
                s.bind(("0.0.0.0", p))
                return True
            except OSError:
                return False
    start = 51000 + (os.getpid() * 7) % 4000
    ok = (p for p in range(start, 59000, 2) if free(p) and free(p + 1) and free(p + 1 - 41000))
    p = next(ok)
    return p, p + 1


# --- run state --------------------------------------------------------------

def save(run):
    tmp = Path(run["dir"]) / "run.json.tmp"
    tmp.write_text(json.dumps(run, indent=2))
    tmp.replace(Path(run["dir"]) / "run.json")


def load(run_id=None):
    found = sorted((HOME / "runs").glob("*/run.json"))
    if run_id:
        found = [p for p in found if p.parent.name == run_id]
    if not found:
        sys.exit("no run found; start one with: up")
    if len(found) > 1:
        sys.exit("several runs exist, pass --run <id>: " + ", ".join(p.parent.name for p in found))
    return json.loads(found[0].read_text())


def mongo(run, js):
    """Evaluate read-only JavaScript in the run's database, returning parsed JSON."""
    out = sh("docker", "exec", run["mongo"], "mongosh", "dvfs", "--quiet", "--eval", f"EJSON.stringify({js})")
    return json.loads(out.strip().splitlines()[-1])


def log_text(run, name):
    return (Path(run["dir"]) / f"{name}.log").read_text(encoding="utf-8", errors="replace")


def registered(run):
    return mongo(run, 'db.fileservers.findOne({_id:"fs1",status:"healthy"})')


def up(_args):
    t0 = time.time()
    run_id = time.strftime("%Y%m%d-%H%M%S") + f"-{os.getpid()}"
    rdir = HOME / "runs" / run_id
    rdir.mkdir(parents=True)
    run = {"id": run_id, "dir": str(rdir), "evidence": str(HOME / "evidence" / run_id), "procs": {}, "mongo": None}
    save(run)
    say(f"run {run_id}")

    def start_mongo():
        sh("docker", "info")
        run["mongo"] = sh("docker", "run", "-d", "--label", f"{LABEL}={run_id}", "--name", f"{LABEL}-{run_id}",
                          "-p", "127.0.0.1:0:27017", MONGO_IMAGE).strip()
        save(run)
        wait_for("mongo to answer a query", lambda: mongo(run, "db.runCommand({ping:1})").get("ok") == 1, 60)
        return sh("docker", "port", run["mongo"], "27017/tcp").split()[0].rsplit(":", 1)[1]

    with futures.ThreadPoolExecutor() as pool:  # the build and the database do not depend on each other
        f_mongo, f_build = pool.submit(start_mongo), pool.submit(build)
        mongo_port = f_mongo.result()
        key, how = f_build.result()
    say(f"  mongo on :{mongo_port}; binaries {how} ({key})")

    ms, fs = free_ports()
    bins, certs = HOME / "build" / key, HOME / "certs"
    tls = [f"-tls_cert={certs / 'server.crt'}", f"-tls_key={certs / 'server.key'}", f"-ca_cert={certs / 'ca.crt'}"]
    run.update(build=key, ms_port=ms, fs_port=fs, metrics_port=fs - 41000)
    run["procs"] = {
        "metaserver": {"argv": [str(bins / f"metaserver{EXE}"), f"-port={ms}",
                                f"-mongo_uri=mongodb://127.0.0.1:{mongo_port}/dvfs", *tls]},
        "fileserver": {"argv": [str(bins / f"fileserver{EXE}"), "-id=fs1", f"-port={fs}", f"-data={rdir / 'data'}",
                                f"-meta_addr=127.0.0.1:{ms}", "-own_ip=127.0.0.1", "-meta_retry_interval=1s", *tls]},
    }
    start_proc(run, "metaserver")
    wait_for("metaserver to listen", lambda: port_open(ms))
    start_proc(run, "fileserver")
    wait_for("fs1 to register", lambda: registered(run))
    say(f"READY in {time.time() - t0:.0f}s: metaserver :{ms}, fileserver :{fs}, metrics :{fs - 41000}")
    say(f"evidence -> {run['evidence']}")


def doctor(args):
    run = load(args.run)
    checks = []

    def check(name, fn):
        try:
            ok, detail = fn()
        except Exception as e:
            ok, detail = False, f"{type(e).__name__}: {e}"
        checks.append(ok)
        say(f"{'ok  ' if ok else 'FAIL'} {name}: {detail}")

    def metrics():
        with urllib.request.urlopen(f"http://127.0.0.1:{run['metrics_port']}/metrics", timeout=5) as r:
            m = json.load(r)
        return r.status == 200, f"HTTP {r.status}, {len(m)} fields"

    say(f"run {run['id']}")
    for name, port in (("metaserver", run.get("ms_port")), ("fileserver", run.get("fs_port"))):
        check(f"{name} is ours and listening", lambda: (alive(run["procs"][name]) and port_open(port),
                                                        f"pid {run['procs'][name]['pid']} port {port}"))
    check("build matches the working tree", lambda: ((h := source_hash()) == run["build"],
                                                     f"running {run['build']}, tree {h}"))
    check("fileserver metrics", metrics)
    check("fs1 healthy in mongo", lambda: ((d := registered(run)) is not None, json.dumps(d)))
    check("disk above the 20 GiB fileserver reserve",
          lambda: ((g := shutil.disk_usage(run["dir"]).free / 2**30) > 21, f"{g:.0f} GiB free"))
    sys.exit(0 if all(checks) else 1)


def down(args):
    run = load(args.run)
    ev = Path(run["evidence"])
    ev.mkdir(parents=True, exist_ok=True)
    for name in reversed(list(run["procs"])):
        stop_proc(run, name)
    cid = run["mongo"] or subprocess.run(["docker", "ps", "-aq", "--filter", f"label={LABEL}={run['id']}"],
                                         capture_output=True, text=True).stdout.strip()
    if cid:
        sh("docker", "rm", "-f", "-v", cid)
    for log in Path(run["dir"]).glob("*.log"):
        shutil.copy(log, ev / log.name)
    shutil.rmtree(run["dir"])
    # Keep the running build and drop older ones; they are only a cache.
    for old in (HOME / "build").iterdir():
        in_use = any(json.loads(p.read_text()).get("build") == old.name for p in (HOME / "runs").glob("*/run.json"))
        if old.name != run.get("build") and not in_use:
            shutil.rmtree(old, ignore_errors=True)
    say(f"stopped {run['id']}; evidence kept in {ev}")


# --- the client under a PTY --------------------------------------------------

ROWS, COLS = 50, 200
TOKEN = re.compile(r"\x1b\[([?>=]?)([0-9;]*)[ -/]*([@-~])|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[()][0-9A-Za-z]|\x1b([^\[\]()])"
                   r"|([\x00-\x1a\x1c-\x1f])|([^\x00-\x1f]+)")
PARTIAL = re.compile(r"\x1b(?:\[[?>=]?[0-9; -/]*|\][^\x07\x1b]*\x1b?|[()])?$")


class Screen:
    """What the user sees, plus scrollback.

    The Windows pseudo-console repaints everything below the cursor on each
    keystroke, so the byte stream is not readable as text. Rows are absolute:
    row 0 is the first line ever shown and numbers never shift.
    """

    def __init__(self):
        self.rows, self.top, self.y, self.x, self.saved, self.pending = [""], 0, 0, 0, (0, 0), ""

    def _put(self, text):
        while text:
            if self.x >= COLS:
                self.x = 0
                self._down()
            part, text = text[:COLS - self.x], text[COLS - self.x:]
            row = self._row().ljust(self.x)
            self.rows[self.top + self.y] = row[:self.x] + part + row[self.x + len(part):]
            self.x += len(part)

    def _row(self):
        while len(self.rows) <= self.top + self.y:
            self.rows.append("")
        return self.rows[self.top + self.y]

    def _down(self):
        if self.y == ROWS - 1:
            self.top += 1
        else:
            self.y += 1
        self._row()

    def feed(self, data):
        data = self.pending + data
        cut = PARTIAL.search(data)
        self.pending, data = (data[cut.start():], data[:cut.start()]) if cut else ("", data)
        for m in TOKEN.finditer(data):
            private, args, final, esc, ctl, text = m.groups()
            if text:
                self._put(text)
            elif ctl == "\n":
                self._down()
            elif ctl == "\r":
                self.x = 0
            elif ctl == "\b":
                self.x = max(0, min(self.x, COLS) - 1)
            elif esc == "7":
                self.saved = (self.y, self.x)
            elif esc == "8":
                self.y, self.x = self.saved
            elif final and not private:
                self._csi(final, [int(a or 0) for a in args.split(";")])

    def _csi(self, final, args):
        n = max(args[0], 1)
        i = self.top + self.y
        if final in "Hf":
            self.y = min(n, ROWS) - 1
            self.x = min(max(args[1] if len(args) > 1 else 1, 1), COLS) - 1
        elif final == "A":
            self.y = max(0, self.y - n)
        elif final == "B":
            self.y = min(ROWS - 1, self.y + n)
        elif final == "C":
            self.x = min(COLS - 1, self.x + n)
        elif final == "D":
            self.x = max(0, self.x - n)
        elif final == "G":
            self.x = min(n, COLS) - 1
        elif final in "KX":
            row = self._row().ljust(self.x)
            end = self.x + n if final == "X" else (self.x if args[0] == 1 else len(row))
            start = 0 if final == "K" and args[0] in (1, 2) else self.x
            self.rows[i] = row[:start] + " " * (end - start) + row[end:]
        elif final == "J":
            self._row()
            if args[0] == 0:
                self.rows[i] = self.rows[i][:self.x]
                del self.rows[i + 1:]
            elif args[0] == 2:
                self.rows[self.top:] = [""] * (self.y + 1)

    def text(self, since=0):
        return "\n".join(r.rstrip() for r in self.rows[since:]).rstrip()


class Pty:
    """Smallest common PTY: spawn, write, read-until-EOF thread, kill."""

    def __init__(self, argv, cwd, env):
        self.screen, self.lock, self.eof = Screen(), threading.Lock(), False
        if WIN:
            import winpty
            self.p = winpty.PtyProcess.spawn(argv, cwd=str(cwd), env=env, dimensions=(ROWS, COLS))
        else:
            import fcntl
            import pty
            import struct
            import termios
            # Not pty.fork(): journeys run in threads, and forking a threaded process can deadlock.
            self.fd, tty = pty.openpty()
            fcntl.ioctl(tty, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLS, 0, 0))
            self.p = subprocess.Popen(argv, cwd=cwd, env=env, stdin=tty, stdout=tty, stderr=tty,
                                      start_new_session=True)
            os.close(tty)
        self.reader = threading.Thread(target=self._pump, daemon=True)
        self.reader.start()

    def _pump(self):
        while True:
            try:
                data = self.p.read(65536) if WIN else os.read(self.fd, 65536).decode("utf-8", "replace")
            except (EOFError, OSError):
                data = ""
                break
            if not data and not WIN:
                break
            with self.lock:
                self.screen.feed(data)
        self.eof = True

    def write(self, s):
        self.p.write(s) if WIN else os.write(self.fd, s.encode())

    def text(self, since=0):
        with self.lock:
            return self.screen.text(since)

    def row(self):
        """Absolute row of the cursor."""
        with self.lock:
            return self.screen.top + self.screen.y

    def kill(self):
        if WIN:
            self.p.close(force=True)
        else:
            self.p.kill()
            self.p.wait()
            self.reader.join(5)  # closing the fd under a blocked read could hit a reused fd
            os.close(self.fd)


def mock_token(email):
    b64 = lambda o: base64.urlsafe_b64encode(json.dumps(o).encode()).decode().rstrip("=")
    claims = {"email": email, "email_verified": True, "aud": "mock-client-id", "exp": int(time.time()) + 86400}
    return f"mock-jwt.{b64({'alg': 'RS256'})}.{b64(claims)}.c2ln"


class Client:
    """One user at one terminal, in a private cwd and home directory."""

    def __init__(self, run, user, evidence):
        self.user = user if "@" in user else f"{user}@example.com"
        self.cwd = Path(run["dir"]) / "clients" / f"{user}-{time.time_ns()}"
        self.cwd.mkdir(parents=True)
        self.out = Path(evidence) / f"{user}-{time.time_ns()}.transcript.txt"
        env = {**os.environ, "DVFS_AUTH_MOCK": "true", "TERM": "xterm"}
        for k in ("HOME", "USERPROFILE", "TMP", "TEMP", "TMPDIR"):
            env[k] = str(self.cwd)
        exe = HOME / "build" / run["build"] / f"client{EXE}"
        self.pos = 0
        self.pty = Pty([str(exe), "-use_gist=false", "-ip_addr=127.0.0.1", f"-port={run['ms_port']}"], self.cwd, env)

    def __enter__(self):
        return self

    def __exit__(self, *_):
        try:
            if not self.pty.eof:
                at_menu = self.pty.text().rsplit("\n", 1)[-1].startswith("Select root")
                self.pty.write("0\r" if at_menu else "exit\r")
                try:
                    wait_for("exit", lambda: self.pty.eof or "Goodbye!" in self.pty.text(self.pos), 5)
                except TimeoutError:
                    pass
        finally:
            self.out.write_text(self.pty.text(), encoding="utf-8")
            self.pty.kill()

    def expect(self, pattern, timeout=20):
        """Wait for pattern on rows not yet consumed; return the text up to its end."""
        rx = re.compile(pattern, re.M)

        def look():
            new = self.pty.text(self.pos)
            m = rx.search(new)
            if m:
                self.pos = self.pty.row()
                return (new[:m.end()],)
            if self.pty.eof:
                raise Fatal(f"{self.user}: client exited while waiting for /{pattern}/\n{new[-1500:]}")
        try:
            return wait_for(f"{self.user}: /{pattern}/", look, timeout, 0.05)[0]
        except TimeoutError as e:
            raise AssertionError(f"{e}\n--- unread output ---\n{self.pty.text(self.pos)[-1500:]}") from None

    def login(self):
        self.expect(r"Enter your email:")
        self.pty.write(self.user + "\r")
        self.expect(r"Paste your token:")
        self.pty.write(mock_token(self.user) + "\r")
        return self.roots()

    def roots(self):
        """Parse the root menu into {(name, owner): number}."""
        menu = self.expect(r"Select root \[1-\d+\] or 0 to exit:")
        return {(m[2], m[3]): int(m[1]) for m in re.finditer(r"^\s+(\d+)\s+(\S+)\s+(\S+)\s*$", menu, re.M)}

    def open(self, roots, name="mydrive", owner="you"):
        self.pty.write(f"{roots[(name, owner)]}\r")
        self.expect(r"Type 'help' for available commands[\s\S]*?^dvfs>$")
        return self

    def run(self, line, expect=r"", timeout=20):
        """Type a command and return its output. `expect` must match that output."""
        self.pos = self.pty.row()
        self.pty.write(line + "\r")
        # The prompt gets a line of its own only after the command returns. A notice that
        # arrives just then is printed below it, and the client does not redraw the prompt.
        shown = self.expect(rf"^(?:dvfs> )?{re.escape(line)}$[\s\S]*?^dvfs>(?:\n(?:\[NOTIFY\].*)?)*\Z", timeout)
        out = shown.split(line, 1)[1].rsplit("\ndvfs>", 1)[0].strip("\n")
        if not re.search(expect, out):
            raise AssertionError(f"{self.user}: `{line}` did not print /{expect}/\n--- output ---\n{out}")
        return out

    def leave_root(self):
        self.pty.write("cd ..\r")
        return self.roots()


# --- journeys ---------------------------------------------------------------

class Proof:
    def __init__(self, run, name):
        self.run, self.name, self.checks = run, name, []
        self.tag = f"{name.replace('-', '')}-{time.strftime('%H%M%S')}"  # fresh users on every drive
        self.dir = Path(run["evidence"]) / f"{name}-{time.strftime('%H%M%S')}"
        self.dir.mkdir(parents=True)
        self.data = Path(run["dir"]) / "data"

    def check(self, what, ok, detail=""):
        self.checks.append({"check": what, "ok": bool(ok), "detail": str(detail)[:2000]})

    def client(self, user):
        return Client(self.run, f"{user}.{self.tag}", self.dir)

    def on_disk(self, client, rel):
        return self.data / client.user / rel

    def shares(self, grantee):
        return mongo(self.run, f"db.shares.find({{'_id.grantee':{json.dumps(grantee.user)}}}).toArray()")


def j_login_roots(p):
    with p.client("alice") as a:
        roots = a.login()
        p.check("menu offers the user's own drive", ("mydrive", "you") in roots, roots)
        a.open(roots)
        p.check("pwd shows the selected root", "mydrive" in a.run("pwd"))
        user = mongo(p.run, f"db.users.findOne({{_id:{json.dumps(a.user)}}})")
        p.check("placement stored in mongo", user and user["home_node_id"] == "fs1", user)
        p.check("home directory created on the fileserver", p.on_disk(a, "").is_dir())
        p.check("cd .. at the top returns to the root menu", ("mydrive", "you") in a.leave_root())
    with p.client("mallory") as m:
        m.expect(r"Enter your email:")
        m.pty.write(m.user + "\r")
        m.expect(r"Paste your token:")
        m.pty.write(mock_token("someone.else@example.com") + "\r")
        p.check("a token for another email is refused", m.expect(r"token verification failed: .*does not match"))


def j_files(p):
    with p.client("alice") as a:
        a.open(a.login())
        big = os.urandom(9 * 1024 * 1024 + 123)  # spans three 4 MiB chunks
        (a.cwd / "big.bin").write_bytes(big)
        (a.cwd / "note.txt").write_text("hello from verify")
        a.run("mkdir docs", r"Directory 'docs' created successfully")
        a.run("cd docs")
        p.check("pwd follows cd", "mydrive/docs" in a.run("pwd"))
        a.run("create empty.txt", r"File 'empty.txt' created successfully")
        a.run("upload note.txt", r"'note.txt' uploaded successfully")
        a.run("upload big.bin", r"'big.bin' uploaded successfully", 60)
        ls = a.run("ls", r"Name\s+Type\s+Size")
        p.check("ls lists names, types and sizes", re.search(rf"big\.bin\s+file\s+{len(big)}\b", ls)
                and re.search(r"note\.txt\s+file\s+17\b", ls) and "empty.txt" in ls, ls)
        p.check("read prints the content", "hello from verify" in a.run("read note.txt", r"Contents of 'note.txt':"))
        a.run("download big.bin", r"'big.bin' downloaded successfully", 60)
        p.check("downloaded bytes equal the uploaded bytes", (a.cwd / "Download" / "big.bin").read_bytes() == big)
        p.check("bytes on the fileserver's disk are equal", p.on_disk(a, "docs/big.bin").read_bytes() == big)
        a.run("delete note.txt", r"Successfully deleted 'note.txt'")
        p.check("delete removes the file from the server", not p.on_disk(a, "docs/note.txt").exists())
        p.check("reading a deleted file reports an error", "Error:" in a.run("read note.txt"))
    with p.client("alice") as a:  # a fresh process has no client cache
        a.open(a.login())
        a.run("cd docs")
        ls = a.run("ls", r"Name\s+Type\s+Size")
        p.check("state survives a new session", "big.bin" in ls and "note.txt" not in ls, ls)


def j_reupload(p):
    def fetch(url=f"http://127.0.0.1:{p.run['metrics_port']}/metrics"):
        with urllib.request.urlopen(url, timeout=5) as r:
            return json.load(r)

    with p.client("alice") as a:
        a.open(a.login())
        note = a.cwd / "note.txt"
        for text in ("long first version", "short"):
            note.write_text(text)
            a.run("upload note.txt --replace", r"uploaded successfully")
        p.check("a shorter version replaces the longer one", p.on_disk(a, "note.txt").read_bytes() == b"short",
                p.on_disk(a, "note.txt").read_bytes())
        (a.cwd / "thesis.bin").write_bytes(b"the only copy")
        a.run("upload thesis.bin", r"uploaded successfully")
        with open(a.cwd / "thesis.bin", "wb") as f:
            f.truncate(2**30)  # sparse here, long enough on the wire to be cut off
        before = fetch()["bytes_written_total"]
        a.pty.write("upload thesis.bin --replace\r")
        wait_for("the server to store part of the new version",
                 lambda: fetch()["bytes_written_total"] > before, every=0.02)
        failed = fetch()["failed_writes_total"]
        a.pty.kill()
    wait_for("the server to notice the lost client", lambda: fetch()["failed_writes_total"] > failed, 30)
    kept = p.on_disk(a, "thesis.bin")
    p.check("an interrupted re-upload keeps the original", kept.exists() and kept.read_bytes() == b"the only copy",
            f"exists={kept.exists()}")
    with p.client("alice") as a:
        a.open(a.login())
        ls = a.run("ls")
        p.check("the original is still listed, and nothing else", re.search(r"thesis\.bin\s+file\s+13\b", ls)
                and len(re.findall(r"\sfile\s", ls)) == 2, ls)
        p.check("no partial data is left on disk",
                sum(f.stat().st_size for f in p.on_disk(a, "").rglob("*") if f.name != ".acl") == len("short") + 13,
                [str(f) for f in p.on_disk(a, "").rglob("*")])


def j_empty_upload(p):
    with p.client("alice") as a:
        a.open(a.login())
        pid = p.run["procs"]["fileserver"]["pid"]
        (a.cwd / "zero.txt").write_text("")
        p.check("an empty file uploads", "uploaded successfully" in (out := a.run("upload zero.txt")), out)
        p.check("the fileserver is still running", alive(p.run["procs"]["fileserver"]), f"pid {pid}")
        p.check("it is stored with no bytes", p.on_disk(a, "zero.txt").stat().st_size == 0)
        (a.cwd / "zero.txt").write_text("now with text")
        a.run("upload zero.txt --replace", r"uploaded successfully")
        (a.cwd / "zero.txt").write_text("")
        a.run("upload zero.txt --replace", r"uploaded successfully")
        p.check("an empty version replaces a longer one", p.on_disk(a, "zero.txt").stat().st_size == 0)


def j_name_taken(p):
    with p.client("bob") as b, p.client("alice") as a:
        b_roots = b.login()
        a.open(a.login())
        a.run("mkdir team", r"created successfully")
        a.run("cd team")
        a.run(f"sharewith {b.user}", r"shared successfully")
        b.open(b_roots)
        b.open(b.leave_root(), "team", a.user)
        (a.cwd / "plan.txt").write_text("version one")
        (b.cwd / "plan.txt").write_text("from bob")
        a.run("upload plan.txt", r"'plan.txt' uploaded successfully")

        def answer(client, key, done, meanwhile=lambda: None):
            client.pos = client.pty.row()
            client.pty.write("upload plan.txt\r")
            asked = client.expect(r"^Choose r, k or c:")
            meanwhile()
            client.pty.write(key)
            client.expect(done + r"[\s\S]*?^dvfs>")
            return asked

        stored = lambda: {f.name: f.read_text() for f in p.on_disk(a, "team").glob("*.txt")}
        asked = answer(b, "c\r", r"Upload cancelled")
        p.check("the question names the file and its size", "'plan.txt' (11 bytes) already exists here" in asked, asked)
        p.check("cancel changes nothing", stored() == {"plan.txt": "version one"}, stored())
        answer(b, "\x03", r"Upload cancelled")
        p.check("Ctrl+C at the question cancels, and the shell goes on", "plan.txt" in b.run("ls"))
        answer(b, "k\r", r"uploaded successfully as 'plan\(1\)\.txt'")
        p.check("keep both stores the new file beside the old one",
                stored() == {"plan.txt": "version one", "plan(1).txt": "from bob"}, stored())
        p.check("the new name can be used in the shell", "from bob" in b.run("read plan(1).txt", r"Contents of"))
        a.expect(r"\[NOTIFY\] File updated[^\n]*")
        (a.cwd / "other.txt").write_text("other")
        answer(b, "r\r", r"'plan\.txt' uploaded successfully",
               meanwhile=lambda: (a.run("upload other.txt", r"uploaded successfully"), b.expect(r"\[NOTIFY\][^\n]*")))
        p.check("replace stores the new version, also after a notice arrived at the question",
                stored()["plan.txt"] == "from bob", stored())
        before = stored()
        out = b.run("upload plan.txt --keep-both", r"as 'plan\(2\)\.txt'")
        p.check("a flag answers the question", "Choose" not in out and len(stored()) == len(before) + 1, out)


def j_sharing(p):
    with p.client("bob") as b, p.client("alice") as a:
        b_roots = b.login()  # a grantee must have logged in once
        p.check("nothing is shared at first", len(b_roots) == 1, b_roots)
        a.open(a.login())
        (a.cwd / "plan.txt").write_text("shared plan")
        a.run("mkdir proj", r"created successfully")
        a.run("cd proj")
        a.run("upload plan.txt", r"uploaded successfully")
        a.run(f"sharewith {b.user}", r"Root directory shared successfully")
        docs = p.shares(b)
        p.check("grant stored in mongo", len(docs) == 1 and docs[0]["_id"]["owner"] == a.user, docs)
        b.open(b_roots)
        b_roots = b.leave_root()
        p.check("grantee sees the shared root", ("proj", a.user) in b_roots, b_roots)
        b.open(b_roots, "proj", a.user)
        p.check("grantee reads the owner's file", "shared plan" in b.run("read plan.txt", r"Contents of"))
        a.run(f"unsharewith {b.user}", r"Root directory unshared successfully")
        p.check("grant removed from mongo", p.shares(b) == [])
        stale = b.run("download plan.txt")
        p.check("an open session loses access at once", "Error:" in stale, stale)
        b_roots = b.leave_root()
        p.check("the shared root is gone from the menu", len(b_roots) == 1, b_roots)


def j_trash(p):
    with p.client("alice") as a:
        a.open(a.login())
        for n in ("keep.txt", "gone.txt"):
            (a.cwd / n).write_text(f"content of {n}")
            a.run(f"upload {n}", r"uploaded successfully")
        a.run("trash keep.txt", r"Moved 'keep.txt' to trash")
        a.run("trash gone.txt", r"Moved 'gone.txt' to trash")
        p.check("trashed files leave ls", "keep.txt" not in a.run("ls"))
        t = a.run("show_trash", r"Name\s+Type\s+Size")
        p.check("show_trash lists both", "keep.txt" in t and "gone.txt" in t, t)
        p.check("file moved, not deleted, on disk", p.on_disk(a, ".trash/keep.txt").exists()
                and not p.on_disk(a, "keep.txt").exists())
        p.check("cd into .trash is refused", "access denied" in a.run("cd .trash"))
        a.run("restore keep.txt", r"Restored 'keep.txt'")
        p.check("restored content is intact", "content of keep.txt" in a.run("read keep.txt", r"Contents of"))
        a.run("clear_trash", r"Permanently deleted 1 ")
        a.run("show_trash", r"\(trash is empty\)")
        p.check("cleared file is gone from disk", not p.on_disk(a, ".trash/gone.txt").exists())


def j_invalidation(p):
    with p.client("bob") as b, p.client("alice") as a:
        b_roots = b.login()
        a.open(a.login())
        (a.cwd / "v.txt").write_text("version one")
        a.run("mkdir live", r"created successfully")
        a.run("cd live")
        a.run("upload v.txt", r"uploaded successfully")
        a.run(f"sharewith {b.user}", r"shared successfully")
        b.open(b_roots)
        b.open(b.leave_root(), "live", a.user)
        b.run("read v.txt", r"version one")
        p.check("content is cached after read", re.search(r"v\.txt \(file \(cached: true\)\)", b.run("viscache")))
        (a.cwd / "new.txt").write_text("brand new")
        a.run("upload new.txt", r"uploaded successfully")
        p.check("grantee is told about a new file", b.expect(r"\[NOTIFY\] New file uploaded[^\n]*"))
        p.check("ls shows the new file without a refresh", "new.txt" in b.run("ls", r"Name\s+Type\s+Size"))
        (a.cwd / "v.txt").write_text("version two")
        up2 = a.run("upload v.txt --replace")
        p.check("owner can upload over an existing file", "uploaded successfully" in up2, up2)
        p.check("grantee is told about the update", b.expect(r"\[NOTIFY\] File updated[^\n]*"))
        got = b.run("read v.txt", r"Contents of")
        p.check("grantee reads the new version", "version two" in got, got)
        a.run("mkdir box", r"created successfully")
        p.check("grantee is told about a new folder", b.expect(r"\[NOTIFY\] New file uploaded or folder[^\n]*"))
        p.check("ls shows the new folder", re.search(r"box\s+dir", b.run("ls")))
        a.run("trash box", r"Moved 'box'")
        p.check("grantee is told about a trashed folder", b.expect(r"\[NOTIFY\] A file or folder was deleted[^\n]*"))
        p.check("ls drops the trashed folder", not re.search(r"box\s+dir", b.run("ls")))
        a.run("restore box", r"Restored 'box'")
        p.check("grantee is told about a restored folder", b.expect(r"\[NOTIFY\] New file uploaded or folder[^\n]*"))
        b.run("cd box")
        (a.cwd / "v.txt").write_text("version tre")
        a.run("upload v.txt --replace", r"uploaded successfully")
        b.run("cd ..")
        got = b.run("read v.txt", r"Contents of")
        p.check("a change made while away is read after cd ..", "version tre" in got, got)
        time.sleep(50)  # the fileserver counts a user as inactive after 45 seconds
        (a.cwd / "late.txt").write_text("late")
        a.run("upload late.txt", r"uploaded successfully")
        p.check("an idle grantee is still told", b.expect(r"\[NOTIFY\] New file uploaded[^\n]*"))
        p.check("ls shows the late file", "late.txt" in b.run("ls"))
        # By now bob has been told about both uploads, so alice's own notice would have arrived too.
        p.check("the uploader is not told about their own uploads", "[NOTIFY]" not in a.pty.text(), a.pty.text())


def j_quota(p):
    mb = 2**20

    def restart_with_quota(user, size):  # the admin console is not driven; this is the file it makes the fileserver write
        stop_proc(p.run, "fileserver")
        (p.data / "quota_config.json").write_text(json.dumps({user: size}))
        start_proc(p.run, "fileserver")
        wait_for("the fileserver to listen", lambda: port_open(p.run["fs_port"]))

    with p.client("alice") as a:
        a.login()
    restart_with_quota(a.user, 10 * mb)

    def put(client, name, size, fill):
        (client.cwd / name).parent.mkdir(exist_ok=True)
        (client.cwd / name).write_bytes(fill * size)
        out = client.run(f"upload {name.split('/')[0]} --replace", timeout=40)
        return out.replace("\n", "")  # long errors wrap at the edge of the terminal

    with p.client("alice") as a:
        a.open(a.login())
        stored = lambda name: p.on_disk(a, name).read_bytes()
        put(a, "big.bin", 6 * mb, b"1")
        out = put(a, "big.bin", 8 * mb, b"2")
        p.check("replacing is charged for the growth only", stored("big.bin") == b"2" * 8 * mb, out)
        out = put(a, "big.bin", 11 * mb, b"3")
        p.check("a version over the quota is refused and the old one kept",
                "quota exceeded" in out and stored("big.bin") == b"2" * 8 * mb, out)
        put(a, "docs/a.txt", mb, b"1")
    restart_with_quota(a.user, 5 * mb)
    with p.client("alice") as a:
        a.open(a.login())
        for what, name in (("file", "big.bin"), ("folder", "docs/a.txt")):
            out = put(a, name, 10, b"4")
            p.check(f"over quota, a smaller {what} is refused with a way out", "clear_trash" in out, out)
        p.check("over quota, downloads still work", "downloaded successfully" in (out := a.run("download big.bin")), out)
        a.run("trash big.bin", r"Moved 'big.bin' to trash")
        out = put(a, "docs/a.txt", 10, b"4")
        p.check("the trash still counts", "clear_trash" in out, out)
        a.run("clear_trash", r"Permanently deleted 1 ")
        out = put(a, "docs/a.txt", 10, b"4")
        p.check("after emptying the trash, uploads work again", stored("docs/a.txt") == b"4" * 10, out)


def j_restart(p):
    with p.client("bob") as b, p.client("alice") as a:
        b.login()
        a.open(a.login())
        for d in ("kept", "revoked"):
            a.run(f"mkdir {d}", r"created successfully")
            a.run(f"cd {d}")
            a.run(f"sharewith {b.user}", r"shared successfully")
            if d == "revoked":
                a.run(f"unsharewith {b.user}", r"unshared successfully")
            a.run("cd ..")
        old = p.run["procs"]["metaserver"]["pid"]
        stop_proc(p.run, "metaserver")
        (a.cwd / "during.txt").write_text("written while the metaserver was down")
        p.check("an open session keeps working while the metaserver is down",
                "uploaded successfully" in a.run("upload during.txt"))
        mark = len(log_text(p.run, "metaserver"))
        start_proc(p.run, "metaserver")
        wait_for("metaserver to listen", lambda: port_open(p.run["ms_port"]))
        p.check("a new process is serving", p.run["procs"]["metaserver"]["pid"] != old)
        rec = re.search(r"Recovered state: .*", log_text(p.run, "metaserver")[mark:])
        p.check("state was hydrated from mongo", rec and re.search(r" users=[1-9]", rec[0]), rec and rec[0])
    # Only a restarted fileserver registers again and republishes shares from its ACLs.
    mark = len(log_text(p.run, "metaserver"))
    stop_proc(p.run, "fileserver")
    start_proc(p.run, "fileserver")
    wait_for("fs1 to register again", lambda: "FS registered successfully" in log_text(p.run, "metaserver")[mark:])
    with p.client("bob") as b, p.client("alice") as a2:
        a2.open(a2.login())
        p.check("files survive the restart", "during.txt" in a2.run("ls"))
        roots = b.login()
        p.check("a kept share survives the restart", ("kept", a.user) in roots, roots)
        p.check("a revoked share does not come back", ("revoked", a.user) not in roots, roots)


JOURNEYS = {
    "login-roots": j_login_roots, "files": j_files, "reupload": j_reupload,
    "empty-upload": j_empty_upload, "name-taken": j_name_taken, "sharing": j_sharing, "trash": j_trash,
    "invalidation": j_invalidation, "quota": j_quota, "restart": j_restart,
}
EXCLUSIVE = {"restart", "quota", "reupload"}  # two restart servers, one reads server-wide counters


def run_journey(run, name):
    p, err, t0 = Proof(run, name), None, time.time()
    try:
        JOURNEYS[name](p)
    except Exception as e:
        err = str(e) or type(e).__name__
        (p.dir / "error.txt").write_text(traceback.format_exc(), encoding="utf-8")
    try:
        dump = mongo(run, "{users:db.users.find().toArray(),shares:db.shares.find().toArray(),"
                          "fileservers:db.fileservers.find().toArray()}")
        (p.dir / "mongo.json").write_text(json.dumps(dump, indent=2))
    except Exception as e:
        err = err or f"mongo dump failed: {e}"
    ok = not err and all(c["ok"] for c in p.checks)
    result = {"journey": name, "ok": ok, "build": run["build"], "seconds": round(time.time() - t0, 1),
              "error": err, "checks": p.checks}
    (p.dir / "result.json").write_text(json.dumps(result, indent=2), encoding="utf-8")
    return result, p.dir


def report(result):
    r, d = result
    say(f"{'PASS' if r['ok'] else 'FAIL'} {r['journey']} ({r['seconds']}s) {d}")
    for c in r["checks"]:
        say(f"  {'ok  ' if c['ok'] else 'FAIL'} {c['check']}" + ("" if c["ok"] else f"\n       got: {c['detail']}"))
    if r["error"]:
        say("  ERROR " + r["error"].replace("\n", "\n       "))
    return r["ok"]


def drive(args):
    run = load(args.run)
    names = list(JOURNEYS) if args.journey == "all" else [args.journey]
    with futures.ThreadPoolExecutor(max_workers=3) as pool:  # journeys use distinct users
        jobs = [pool.submit(run_journey, run, n) for n in names if n not in EXCLUSIVE]
        oks = [report(j.result()) for j in futures.as_completed(jobs)]
    oks += [report(run_journey(run, n)) for n in names if n in EXCLUSIVE]
    sys.exit(0 if all(oks) else 1)


def repl(args):
    run = load(args.run)
    ev = Path(run["evidence"]) / f"repl-{time.strftime('%H%M%S')}"
    ev.mkdir(parents=True)
    with Client(run, args.user, ev) as c:
        for f in args.put or []:
            shutil.copy(f, c.cwd)
        roots = c.login()
        say(f"roots: {roots}")
        name, _, owner = args.root.partition(":")
        c.open(roots, name, owner or "you")
        for line in args.commands:
            say(f"dvfs> {line}\n" + c.run(line))
    say(f"transcript: {c.out}")


def main():
    for s in (sys.stdout, sys.stderr):
        s.reconfigure(encoding="utf-8", errors="replace")
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(required=True)
    for name, fn in (("up", up), ("doctor", doctor), ("drive", drive), ("repl", repl), ("down", down)):
        s = sub.add_parser(name)
        s.set_defaults(fn=fn)
        if name != "up":
            s.add_argument("--run", help="run id, needed only when several runs exist")
        if name == "drive":
            s.add_argument("journey", choices=[*JOURNEYS, "all"])
        if name == "repl":
            s.add_argument("--user", required=True)
            s.add_argument("--root", default="mydrive", help="NAME or NAME:OWNER_EMAIL")
            s.add_argument("--put", action="append", help="copy a local file into the client's cwd first")
            s.add_argument("commands", nargs="+")
    args = ap.parse_args()
    args.fn(args)


if __name__ == "__main__":
    main()
