#!/usr/bin/env python3
"""Smoke test for `krun debug`: traffic, terminal closure, and cleanup.

Usage: debug.py <krun binary> <smoke-app project directory>

Needs a cluster with the debug runtime installed, smoke-app deployed, the
smoke-test registry running, and passwordless sudo. Run as a regular user.
"""

import http.server
import os
import pty
import select
import signal
import subprocess
import sys
import threading
import time
import urllib.request
from pathlib import Path

SERVICE = "smoke-app"
AGENT = "krun-traffic-agent"
INTERCEPT_PORT = 5001
DEPENDENCY_HOST = "registry.default.svc"
DEPENDENCY_URL = f"http://{DEPENDENCY_HOST}:5000/v2/"
LOCAL_BODY = "served by the local app"
CLUSTER_BODY = "ok"
HOSTS_FILE = Path("/etc/hosts")
HOSTS_SOCKET = Path("/run/krun/krun-hosts.sock")

krun = os.path.abspath(sys.argv[1])
helper = os.path.join(os.path.dirname(krun), "krun-helper")
env_file = Path(sys.argv[2], "app", ".env")


def step(message):
    print(f"--- {message}", flush=True)


def run(*args, check=True, timeout=120):
    """Run a command with captured output.

    Capturing waits for every holder of the pipe, so this hangs, and fails on
    the timeout, if a daemon krun started keeps krun's output open.
    """
    result = subprocess.run(
        args,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        timeout=timeout,
    )
    print(f"$ {' '.join(args)} (exit {result.returncode})\n{result.stdout.rstrip()}", flush=True)
    if check and result.returncode != 0:
        raise AssertionError(f"{' '.join(args)} exited with status {result.returncode}")
    return result


def run_in_terminal(*args, timeout=120):
    """Run a command in its own terminal, then close that terminal."""
    pid, terminal = pty.fork()
    if pid == 0:
        os.execv(args[0], args)

    output = b""
    status = None
    deadline = time.monotonic() + timeout
    while status is None:
        if time.monotonic() > deadline:
            os.kill(pid, signal.SIGKILL)
            os.waitpid(pid, 0)
            os.close(terminal)
            raise AssertionError(f"{' '.join(args)} timed out:\n{output.decode(errors='replace')}")
        output += read_available(terminal)
        waited, wait_status = os.waitpid(pid, os.WNOHANG)
        if waited:
            status = os.waitstatus_to_exitcode(wait_status)
    output += read_available(terminal)
    os.close(terminal)

    text = output.decode(errors="replace")
    print(f"$ {' '.join(args)} (in a terminal, exit {status})\n{text.rstrip()}", flush=True)
    assert status == 0, f"{' '.join(args)} exited with status {status}"
    return text


def read_available(terminal):
    data = b""
    while select.select([terminal], [], [], 0.2)[0]:
        try:
            chunk = os.read(terminal, 65536)
        except OSError:  # Every process has closed the terminal.
            break
        if not chunk:
            break
        data += chunk
    return data


def wait_for(description, check, timeout=90):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            if check():
                return
            last = None
        except (OSError, subprocess.SubprocessError, AssertionError) as error:
            last = error
        time.sleep(1)
    raise AssertionError(f"timed out waiting for {description}" + (f": {last}" if last else ""))


def kubectl(*args):
    return subprocess.run(
        ["kubectl", *args], capture_output=True, text=True, check=True, timeout=30
    ).stdout


def cluster_response():
    """Request the service from the registry pod, found by label so a
    registry run as a StatefulSet works too."""
    pod = kubectl("get", "pods", "-l", "app=registry", "-o", "jsonpath={.items[0].metadata.name}")
    return kubectl(
        "exec", pod, "--", "wget", "-q", "-T", "5", "-O-", f"http://{SERVICE}.default.svc/"
    ).strip()


def pod_containers():
    names = kubectl(
        "get", "pods", "-l", f"app={SERVICE}", "-o", "jsonpath={.items[*].spec.containers[*].name}"
    )
    return sorted(names.split())


def helper_processes():
    """Map each running krun helper's arguments to the user it runs as.

    sudo stays behind as the parent of the hosts writer, and its command line
    also names the helper binary, so match on the program itself.
    """
    processes = {}
    for entry in Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        try:
            args = (entry / "cmdline").read_bytes().decode(errors="replace").split("\0")
            uid = entry.stat().st_uid
        except OSError:
            continue
        if args[0] == helper:
            processes[" ".join(args[1:]).strip()] = uid
    return processes


def hosts_writer_uids():
    return [uid for args, uid in helper_processes().items() if args.startswith("hosts-daemon")]


def helper_uids():
    return [uid for args, uid in helper_processes().items() if not args.startswith("hosts-daemon")]


def check_process_owners():
    assert hosts_writer_uids() == [0], f"hosts writer must run once, as root: {helper_processes()}"
    assert helper_uids() == [os.getuid()], f"helper must run once, unprivileged: {helper_processes()}"


def dependency_reachable():
    with urllib.request.urlopen(DEPENDENCY_URL, timeout=5) as response:
        return response.status == 200


def check_session_active():
    wait_for("the local app to receive cluster traffic", lambda: cluster_response() == LOCAL_BODY)
    wait_for("the dependency to be reachable by its cluster name", dependency_reachable)
    assert DEPENDENCY_HOST in HOSTS_FILE.read_text(), "the hosts block is missing"


class LocalApp(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = LOCAL_BODY.encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


def test():
    hosts_before = HOSTS_FILE.read_text()
    assert "KRUN" not in hosts_before, "the hosts file already has a krun block"
    assert not helper_processes(), f"krun helpers are already running: {helper_processes()}"

    step("an unknown service fails")
    assert run(krun, "debug", "enable", "no-such-service", check=False).returncode != 0

    step("traffic reaches the cluster app before debugging")
    wait_for("the cluster app to respond", lambda: cluster_response() == CLUSTER_BODY)

    step("enable from a terminal, then close that terminal")
    output = run_in_terminal(krun, "debug", "enable", SERVICE)
    assert "Session created" in output
    assert "could not create env file" not in output
    # The hosts writer runs for the rest of the test; its log must not have
    # reached the terminal that started it.
    assert "Updating hosts file" not in output, "the hosts writer printed into the terminal"
    assert env_file.is_file(), f"{env_file} was not created"
    wait_for("the sidecar", lambda: pod_containers() == sorted([SERVICE, AGENT]))

    step("the session outlives the terminal")
    time.sleep(2)  # Give a terminal hangup time to take the daemons down.
    check_process_owners()
    check_session_active()

    step("list shows the session")
    output = run(krun, "debug", "list").stdout
    assert "Active debug sessions" in output and SERVICE in output

    step("disable restores the cluster app")
    assert "Session removed" in run(krun, "debug", "disable", SERVICE).stdout
    wait_for("the sidecar to be removed", lambda: pod_containers() == [SERVICE])
    wait_for("the cluster app to respond again", lambda: cluster_response() == CLUSTER_BODY)
    assert not env_file.exists(), f"{env_file} was not removed"
    assert DEPENDENCY_HOST not in HOSTS_FILE.read_text(), "the hosts entry was not removed"

    step("stop ends both daemons")
    run(krun, "debug", "helper", "stop")
    wait_for("the daemons to exit", lambda: not helper_processes(), timeout=20)
    assert not HOSTS_SOCKET.exists(), "the hosts writer left its socket behind"

    step("a captured enable returns while the daemons keep running")
    assert "Session created" in run(krun, "debug", "enable", SERVICE).stdout
    check_process_owners()
    check_session_active()

    step("stop with an active session cleans up the hosts file")
    run(krun, "debug", "helper", "stop")
    wait_for("the daemons to exit", lambda: not helper_processes(), timeout=20)
    assert HOSTS_FILE.read_text().rstrip() == hosts_before.rstrip(), "the hosts file was not restored"

    step("a session left in the cluster can be replaced and disabled")
    run(krun, "debug", "enable", SERVICE)
    check_session_active()
    run(krun, "debug", "disable", SERVICE)
    wait_for("the sidecar to be removed", lambda: pod_containers() == [SERVICE])
    wait_for("the cluster app to respond again", lambda: cluster_response() == CLUSTER_BODY)
    run(krun, "debug", "helper", "stop")
    wait_for("the daemons to exit", lambda: not helper_processes(), timeout=20)


def print_diagnostics():
    step("diagnostics")
    print(f"helpers: {helper_processes()}")
    for args in (
        (krun, "debug", "helper", "status"),
        ("cat", str(HOSTS_FILE)),
        ("kubectl", "get", "pods", "-A", "-o", "wide"),
        ("kubectl", "describe", "pods", "-l", f"app={SERVICE}"),
        ("kubectl", "logs", "-l", f"app={SERVICE}", "--all-containers", "--tail=100"),
        ("kubectl", "logs", "-n", "krun-system", "-l", "app.kubernetes.io/name=krun-traffic-manager", "--tail=100"),
    ):
        try:
            run(*args, check=False, timeout=30)
        except (OSError, subprocess.SubprocessError) as error:
            print(f"{args}: {error}")


def main():
    if os.getuid() == 0:
        sys.exit("run as a regular user: the helper must not need root")

    server = http.server.ThreadingHTTPServer(("127.0.0.1", INTERCEPT_PORT), LocalApp)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        test()
    except BaseException:
        print_diagnostics()
        raise
    finally:
        subprocess.run([krun, "debug", "helper", "stop"], stdin=subprocess.DEVNULL, check=False, timeout=30)
        server.shutdown()
    step("passed")


if __name__ == "__main__":
    main()
