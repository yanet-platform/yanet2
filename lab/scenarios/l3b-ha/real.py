from http.server import BaseHTTPRequestHandler, HTTPServer
import socket
import sys
import time
from pathlib import Path


index, port = map(int, sys.argv[1:3])
address = sys.argv[3]
ipv6 = ":" in address
endpoint = f"[{address}]:{port}" if ipv6 else f"{address}:{port}"
body = f"real-{index} ({endpoint})\n".encode()


class Responder(BaseHTTPRequestHandler):
    timeout = 5

    def log_message(self, *args):
        pass

    def do_GET(self):
        try:
            mode, value = Path(f"/run/l3b/fault-{index}").read_text().split()
        except FileNotFoundError:
            mode, value = "normal", "200"
        if mode == "delay":
            time.sleep(int(value) / 1000)
        self.send_response(int(value) if mode == "error" else 200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


class RealServer(HTTPServer):
    address_family = socket.AF_INET6 if ipv6 else socket.AF_INET
    request_queue_size = 128


with RealServer((address, port), Responder) as server:
    server.serve_forever()
