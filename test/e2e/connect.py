"""HTTP proxy for one name: CONNECT to it reaches a port of this machine."""

import http.server
import socket
import sys
import threading

LISTEN, NAME, PORT = int(sys.argv[1]), sys.argv[2], int(sys.argv[3])


class Proxy(http.server.BaseHTTPRequestHandler):
    def do_CONNECT(self):
        if self.path != NAME:
            self.send_error(403)
            return
        with socket.create_connection(("127.0.0.1", PORT), 10) as there:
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
