#!/usr/bin/env python3
"""Open fresh TCP connections to a lab VIP and count the real that answered."""
import asyncio
import json
import math
import socket
import sys
import time

from demo import ALL_VIPS

REQUEST = b"GET / HTTP/1.0\r\nHost: vip\r\n\r\n"


class ConnectTimeout(asyncio.TimeoutError):
    pass


async def send_one(loop, family, address, timeout):
    with socket.socket(family, socket.SOCK_STREAM) as sock:
        sock.setblocking(False)
        deadline = loop.time() + timeout
        try:
            await asyncio.wait_for(loop.sock_connect(sock, address), timeout)
        except asyncio.TimeoutError as error:
            raise ConnectTimeout() from error
        return await asyncio.wait_for(http_request(loop, sock), deadline - loop.time())


async def http_request(loop, sock):
    await loop.sock_sendall(sock, REQUEST)
    response = bytearray()
    while True:
        data = await loop.sock_recv(sock, 4096)
        if not data:
            break
        response.extend(data)
        if len(response) > 8192:
            raise ValueError("response exceeds 8192 bytes")
    headers, separator, body = bytes(response).partition(b"\r\n\r\n")
    status, *fields = headers.split(b"\r\n")
    if not separator or not status.startswith((b"HTTP/1.0 200 ", b"HTTP/1.1 200 ")):
        raise ValueError(f"invalid HTTP response: {status[:80]!r}")
    if any(field.partition(b":")[0].strip().lower() == b"transfer-encoding" for field in fields):
        raise ValueError("unexpected Transfer-Encoding")
    lengths = [field.split(b":", 1)[1].strip() for field in fields
               if field.lower().startswith(b"content-length:")]
    if lengths != [str(len(body)).encode()]:
        raise ValueError("missing or incorrect Content-Length")
    return body


async def measure(host, port, count, concurrency, timeout):
    ipv6 = ":" in host
    family = socket.AF_INET6 if ipv6 else socket.AF_INET
    if ipv6:
        host = socket.inet_ntop(family, socket.inet_pton(family, host))
    address = (host, port, 0, 0) if ipv6 else (host, port)
    loop = asyncio.get_running_loop()
    counts = {f"real-{index}": 0 for index in range(1, 6)}
    listeners = {vip: listener for vip, _, listener in ALL_VIPS.values()}
    endpoints = [listeners[host]] if host in listeners else listeners.values()
    expected = {
        f"{name} ({endpoint}:{18080 + index})\n".encode(): name
        for endpoint in endpoints for index, name in enumerate(counts, 1)
    }
    errors = 0
    invalid_http = 0
    timeouts = connect_timeouts = 0
    done = 0
    next_index = 0
    tty = sys.stderr.isatty()

    async def worker():
        nonlocal done, errors, next_index, invalid_http, timeouts, connect_timeouts
        while True:
            index = next_index
            next_index += 1
            if index >= count:
                return
            try:
                body = await send_one(loop, family, address, timeout)
                if body not in expected:
                    raise ValueError(f"unexpected response {body[:80]!r}")
                counts[expected[body]] += 1
            except (ConnectionError, asyncio.TimeoutError, ValueError) as error:
                if not errors:
                    print(f"request {index + 1}: {error!r}", file=sys.stderr)
                errors += 1
                if isinstance(error, ValueError):
                    invalid_http += 1
                elif isinstance(error, asyncio.TimeoutError):
                    timeouts += 1
                    if isinstance(error, ConnectTimeout):
                        connect_timeouts += 1
            done += 1
            if tty and (done % 500 == 0 or done == count):
                print(f"\r  progress: {done}/{count}", end="", file=sys.stderr, flush=True)

    start = time.monotonic()
    try:
        await asyncio.gather(*(worker() for _ in range(min(concurrency, count))))
    finally:
        if tty:
            print(file=sys.stderr, flush=True)
    elapsed = time.monotonic() - start
    if done != count or sum(counts.values()) + errors != done:
        raise RuntimeError("inconsistent completed request count")
    return dict(
        counts=[counts[f"real-{index}"] for index in range(1, 6)],
        total=done,
        errors=errors,
        invalid_http=invalid_http,
        timeouts=timeouts,
        connect_timeouts=connect_timeouts,
        elapsed=elapsed,
    )


def main():
    if not 3 <= len(sys.argv) <= 6:
        raise SystemExit("usage: traffic.py HOST PORT [COUNT] [CONCURRENCY] [TIMEOUT]")
    host, port = sys.argv[1], int(sys.argv[2])
    count = int(sys.argv[3]) if len(sys.argv) > 3 else 10000
    concurrency = int(sys.argv[4]) if len(sys.argv) > 4 else 16
    timeout = float(sys.argv[5]) if len(sys.argv) > 5 else 5.0
    if not 1 <= port <= 65535 or count <= 0 or concurrency <= 0 or not math.isfinite(timeout) or timeout <= 0:
        raise SystemExit("expected a valid port, positive count and concurrency, and finite positive timeout")
    print(json.dumps(asyncio.run(measure(host, port, count, concurrency, timeout))))


if __name__ == "__main__":
    main()
