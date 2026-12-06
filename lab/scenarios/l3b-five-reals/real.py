from http.server import BaseHTTPRequestHandler, HTTPServer
import sys


index, port = map(int, sys.argv[1:])
body = f"real-{index} (127.0.0.1:{port})\n".encode()


class Responder(BaseHTTPRequestHandler):
    timeout = 5

    def do_GET(self):
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


with HTTPServer(("127.0.0.1", port), Responder) as server:
    server.serve_forever()
