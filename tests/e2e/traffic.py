"""Run inside the external client. Measure new flows separately from TCP reuse."""

import concurrent.futures
import errno
import http.client
import os
import socket
import sys
import time

vip, mode = sys.argv[1:3]
single_client = sys.argv[3:] == ["--single-client"]
target = (vip, 8080)
isolation = mode == "isolation"
if isolation:
    client_net = sys.argv[3]
    backends = sys.argv[4].encode().splitlines()
    mode, count = "check", 1
    timeout = 2
else:
    client_net = "203.0.113"
    backends = [b"echo"]
    count = 32 if single_client else 10
    timeout = 1


def echo(size, until=None):
    conn = http.client.HTTPConnection(*target, timeout=3)
    payload = b"x" * size
    path = "/echo?msg=" + payload.decode()
    samples = []
    while until is None or time.monotonic() < until:
        start = time.monotonic()
        conn.request("GET", path)
        if conn.getresponse().read() != payload:
            raise AssertionError("incorrect echo")
        samples.append(time.monotonic() - start)
        if until is None:
            break
    conn.close()
    return samples


if single_client and mode == "check":
    echo(16384)


if mode == "bench":
    with concurrent.futures.ThreadPoolExecutor(max_workers=16) as pool:
        for flows, size in [(1, 64), (1, 16384), (4, 16384), (16, 16384)]:
            start = time.monotonic()
            jobs = [pool.submit(echo, size, start + 3) for _ in range(flows)]
            times = sorted(t for job in jobs for t in job.result())
            rate = len(times) / (time.monotonic() - start)
            print(f"{flows} TCP x {size} bytes: {rate:.0f} requests/s, "
                  f"{rate * size * 8 / 1e6:.2f} Mbit/s response payload, "
                  f"p95 {times[int(0.95 * len(times))] * 1000:.2f}ms", flush=True)
    sys.exit(0)


def denied(kind, address):
    protocol = socket.SOCK_DGRAM if kind == "udp" else socket.SOCK_STREAM
    with socket.socket(socket.AF_INET, protocol) as sock:
        sock.settimeout(1)
        # A local setup failure is never proof of routing isolation.
        sock.bind(address)
        try:
            sock.connect(target)
            if kind == "udp":
                sock.send(b"hostname")
                sock.recv(256)
        except TimeoutError:
            return
        except OSError as err:
            if err.errno in (errno.EHOSTUNREACH, errno.ENETUNREACH):
                return
            raise
        raise AssertionError((address, kind, "reachable"))


if single_client and mode == "denied":
    for protocol in ("tcp", "udp"):
        denied(protocol, ("0.0.0.0", 0))
    sys.exit(0)


def monitor(kind, source):
    address = ("0.0.0.0" if single_client else f"{client_net}.{source}", 0)
    if source < 13:
        attempts = 0
        while mode == "check" or not os.path.exists("/tmp/stop"):
            denied(kind, address)
            if mode == "check":
                return True
            attempts += 1
            time.sleep(0.5)
        print(f"{kind} via {source}: {attempts} denied probes", flush=True)
        return attempts > 0

    conn = http.client.HTTPConnection(*target, timeout=timeout, source_address=address)
    ok = failed = connects = consecutive = 0
    last = time.monotonic()
    longest = 0
    while (ok < count if mode == "check" else not os.path.exists("/tmp/stop")):
        try:
            if kind == "udp":
                with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
                    sock.settimeout(timeout)
                    sock.bind(address)
                    sock.connect(target)
                    sock.send(b"hostname")
                    data = sock.recv(256)
            else:
                if kind == "tcp":
                    conn.close()
                if conn.sock is None:
                    conn.connect()
                    connects += 1
                    if kind == "persistent":
                        consecutive = 0
                conn.request("GET", "/hostname")
                data = conn.getresponse().read()
            if data.strip() not in backends:
                raise AssertionError((source, kind, data))
            if single_client and mode in ("steady", "recover") and ok == 0:
                with open("/tmp/nektar-ready-" + kind, "w"):
                    pass
            ok += 1
            consecutive += 1
            now = time.monotonic()
            longest = max(longest, now - last)
            last = now
        except (OSError, http.client.HTTPException):
            conn.close()
            if mode == "check":
                raise
            failed += 1
            consecutive = 0
        time.sleep(0.1)
    conn.close()
    longest = max(longest, time.monotonic() - last)
    if mode == "check":
        return consecutive >= count
    print(f"{kind} via {source}: {ok} replies, {failed} errors, "
          f"{connects} TCP opens, longest gap {longest:.3f}s", flush=True)
    if mode == "steady":
        return failed == 0 and ok >= 10 and (kind != "persistent" or connects == 1)
    return consecutive >= 10 and longest < 45


with concurrent.futures.ThreadPoolExecutor(max_workers=9) as pool:
    sources = (14,) if single_client else (11, 12, 13, 14)
    jobs = [pool.submit(monitor, kind, source)
            for source in sources
            for kind in ("tcp", "udp")]
    if not isolation:
        jobs.append(pool.submit(monitor, "persistent", 14))
    if not all(job.result() for job in jobs):
        sys.exit("Traffic did not meet the recovery criteria")
