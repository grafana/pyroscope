from http.server import BaseHTTPRequestHandler, HTTPServer
import time


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        deadline = time.monotonic() + 1
        value = 1
        while time.monotonic() < deadline:
            value = (value * 33 + 1) % 65521
        self.send_response(200)
        self.end_headers()
        self.wfile.write(f"{value}\n".encode())


HTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
