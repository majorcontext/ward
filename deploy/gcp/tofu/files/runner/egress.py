"""Pass TLS connections of the checks with egress to the listed hosts on port 443, and refuse everything else."""

import ipaddress
import re
import socket
import socketserver
import ssl
import sys
import threading
import time

HELLO_LIMIT = 65536
IDLE = 300
ENCRYPTED_CLIENT_HELLO = 0xFE0D


class Refused(Exception):
    pass


def addresses(host):
    found = [a[4][0] for a in socket.getaddrinfo(host, 443, socket.AF_INET, socket.SOCK_STREAM)]
    # A wrong answer of the name server must not lead into the network of the VM or to its metadata server.
    for address in map(ipaddress.ip_address, found):
        if not address.is_global or address.is_multicast:
            raise Refused(f"{host} has the address {address}, which is not public")
    return found


def requested_host(client, hosts):
    head = b""
    # One byte at a time, so that nothing of the TLS bytes behind the request is lost.
    while not head.endswith(b"\r\n\r\n"):
        byte = client.recv(1)
        if not byte or len(head) > 8192:
            raise Refused("the request is not complete")
        head += byte
    line = head.split(b"\r\n", 1)[0].decode("latin-1")
    match = re.fullmatch(r"CONNECT ([^ :]+):([0-9]+) HTTP/1\.[01]", line)
    if not match:
        raise Refused(f"only CONNECT passes: {line[:200]!r}")
    host, port = match.groups()
    if port != "443":
        raise Refused(f"the port {port} is not 443")
    if host not in hosts:
        raise Refused(f"the host {host[:200]!r} is not in the list")
    return host


def extensions(first):
    """Return the types of the extensions of a client hello that the ssl module has read without an error."""
    message = b""
    while len(first) >= 5:
        size = int.from_bytes(first[3:5])
        message += first[5 : 5 + size]
        first = first[5 + size :]
    message = message[4 : 4 + int.from_bytes(message[1:4])]
    at = 34
    at += 1 + message[at]
    at += 2 + int.from_bytes(message[at : at + 2])
    at += 1 + message[at] + 2
    found = set()
    while at < len(message):
        found.add(int.from_bytes(message[at : at + 2]))
        at += 4 + int.from_bytes(message[at + 2 : at + 4])
    return found


def hello(client, host):
    """Return the first bytes of the client when they open TLS for host. Many names share the addresses of a large
    provider, so the name inside TLS must be the one that was asked for."""
    names = []

    def note(_connection, name, _context):
        names.append(name)
        return ssl.ALERT_DESCRIPTION_CLOSE_NOTIFY

    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.sni_callback = note
    incoming = ssl.MemoryBIO()
    reader = context.wrap_bio(incoming, ssl.MemoryBIO(), server_side=True)
    first = b""
    while not names:
        data = client.recv(4096)
        if not data or len(first) > HELLO_LIMIT:
            raise Refused("no TLS begins")
        first += data
        incoming.write(data)
        try:
            reader.do_handshake()
        except ssl.SSLWantReadError:
            continue
        except ssl.SSLError as error:
            if not names:
                raise Refused(f"no TLS begins: {error.reason}") from error
    if names[0] != host:
        raise Refused(f"the TLS name is {names[0]!r} and not {host!r}")
    if ENCRYPTED_CLIENT_HELLO in extensions(first):
        raise Refused("the client hides the real TLS name")
    return first


class Activity:
    """The last time that a connection moved bytes. Both directions share it, because a long download sends nothing."""

    def __init__(self):
        self.seen()

    def seen(self):
        self.last = time.monotonic()

    def idle(self):
        return time.monotonic() - self.last >= IDLE


def receive(source, activity):
    while True:
        try:
            return source.recv(65536)
        except TimeoutError:
            if activity.idle():
                raise


def copy(source, target, activity):
    count = 0
    try:
        while data := receive(source, activity):
            activity.seen()
            target.sendall(data)
            activity.seen()
            count += len(data)
        target.shutdown(socket.SHUT_WR)
    except OSError:
        # An error on one side ends both directions.
        for side in (source, target):
            try:
                side.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
    return count


class Handler(socketserver.BaseRequestHandler):
    def handle(self):
        client = self.request
        client.settimeout(30)
        answered = False
        try:
            host = requested_host(client, self.server.hosts)
            found = addresses(host)
            client.sendall(b"HTTP/1.1 200 OK\r\n\r\n")
            answered = True
            first = hello(client, host)
            with socket.create_connection((found[0], 443), 30) as upstream:
                client.settimeout(IDLE)
                upstream.settimeout(IDLE)
                upstream.sendall(first)
                activity = Activity()
                back = threading.Thread(target=copy, args=(upstream, client, activity))
                back.start()
                sent = len(first) + copy(client, upstream, activity)
                back.join()
            print(f"passed {host}: {sent} bytes sent")
        except (Refused, OSError) as error:
            print(f"refused: {error}")
            if not answered:
                body = f"{error}\n".encode()
                try:
                    client.sendall(b"HTTP/1.1 403 Forbidden\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s" % (len(body), body))
                except OSError:
                    pass


class Proxy(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True
    request_queue_size = 128

    def __init__(self, address, hosts):
        super().__init__(address, Handler)
        self.hosts = frozenset(hosts)


if __name__ == "__main__":
    with Proxy((sys.argv[1], int(sys.argv[2])), sys.argv[3:]) as proxy:
        print(f"listening on port {proxy.server_address[1]}")
        proxy.serve_forever()
