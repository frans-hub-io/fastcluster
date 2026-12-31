"""HTTP proxy for some names: CONNECT to one reaches a port of this machine. Usage: connect.py PORT NAME:443=PORT [*.DOMAIN:443=PORT]"""

import http.server
import socket
import sys
import threading

LISTEN = int(sys.argv[1])
ROUTES = dict(a.split("=") for a in sys.argv[2:])


class Proxy(http.server.BaseHTTPRequestHandler):
    def do_CONNECT(self):
        port = ROUTES.get(self.path) or ROUTES.get("*." + self.path.partition(".")[2])
        if not port:
            self.send_error(403)
            return
        with socket.create_connection(("127.0.0.1", int(port)), 10) as there:
            there.settimeout(60)
            self.connection.settimeout(60)
            self.send_response(200)
            self.end_headers()
            threading.Thread(target=self.back, args=(there,), daemon=True).start()
            self.copy(self.connection, there)
        self.close_connection = True

    def back(self, there):
        self.copy(there, self.connection)

    @staticmethod
    def copy(source, target):
        try:
            while data := source.recv(65536):
                target.sendall(data)
            target.shutdown(socket.SHUT_WR)
        except OSError:
            pass


http.server.ThreadingHTTPServer(("127.0.0.1", LISTEN), Proxy).serve_forever()
