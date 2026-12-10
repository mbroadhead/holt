"""holt capture: a mitmdump addon that also runs the instance's DNS server.

Every name a container looks up that Docker's own DNS does not know (its
siblings and their aliases win) is answered with this container's address
on the asking container's network. What connects next is logged and, per
the capture's forward list, refused or sent on to the real host:
80 and 443 through mitmproxy, any other TCP port through the catch-all
listener iptables redirects to. Records go to the egress log as JSONL.
"""
import ipaddress
import json
import socket
import struct
import threading
import time

from mitmproxy import http

CONF = json.load(open("/holt/capture.json"))
LOG = "/holt/capture.log"
CATCH_ALL = 9999
NETS = [(ipaddress.ip_network(n), v["container"], v["ip"]) for n, v in sorted(CONF["nets"].items())]
lock = threading.Lock()
seen = {}  # client address -> {name: time of its last lookup}, for the catch-all
# How long a lookup names the connections that follow it: pools and resolver
# caches reconnect long after the lookup, without another one.
WINDOW = 600


def container(addr):
    a = ipaddress.ip_address(addr.removeprefix("::ffff:"))
    for net, c, _ in NETS:
        if a in net:
            return c
    return ""


def write(**rec):
    now = time.time()
    stamp = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(now)) + ".%03dZ" % (now % 1 * 1000)
    line = json.dumps({"time": stamp, "instance": CONF["instance"], **rec}) + "\n"
    with lock, open(LOG, "a") as f:
        f.write(line)


def forwarded(host):
    for d in CONF["forward"]:
        if d == "*" or host == d or (d.startswith("*.") and (host == d[2:] or host.endswith(d[1:]))):
            return True
    return False


def question(q):
    i, labels = 12, []
    while q[i]:
        n = q[i]
        labels.append(q[i + 1 : i + 1 + n].decode("ascii", "replace"))
        i += 1 + n
    (qtype,) = struct.unpack(">H", q[i + 1 : i + 3])
    return ".".join(labels).lower(), qtype, i + 5


def dns(ip):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind((ip, 53))
    while True:
        q, (src, port) = s.recvfrom(4096)
        try:
            name, qtype, end = question(q)
        except (IndexError, struct.error):
            continue
        answer = b""
        if qtype == 1:  # A: this container; anything else (AAAA too): no records
            answer = b"\xc0\x0c" + struct.pack(">HHIH", 1, 1, 5, 4) + socket.inet_aton(ip)
        (qflags,) = struct.unpack(">H", q[2:4])
        header = q[:2] + struct.pack(">HHHHH", 0x8080 | (qflags & 0x0100), 1, 1 if answer else 0, 0, 0)
        s.sendto(header + q[12:end] + answer, (src, port))
        if qtype == 1:  # one record per lookup, not one per AAAA or HTTPS query beside it
            with lock:
                seen.setdefault(src, {})[name] = time.time()
            write(container=container(src), host=name, port=0, method="DNS", decision="captured")


def pipe(a, b):
    try:
        while data := a.recv(65536):
            b.sendall(data)
    except OSError:
        pass
    finally:
        a.close()
        b.close()


def catch(conn, src):
    dst = conn.getsockopt(socket.SOL_IP, 80, 16)  # SO_ORIGINAL_DST: the port before the redirect
    (port,) = struct.unpack(">H", dst[2:4])
    # Every name answers with this one address, so the port says nothing of the
    # host: it is the name the client looked up. With several recent names it is
    # a guess, logged as the latest but never forwarded.
    now = time.time()
    with lock:
        recent = sorted((at, n) for n, at in seen.get(src, {}).items() if now - at < WINDOW)
    host = recent[-1][1] if recent else ""
    ok = len(recent) == 1 and forwarded(host)
    write(container=container(src), host=host, port=port, method="TCP", decision="forwarded" if ok else "refused")
    if not ok:
        conn.close()
        return
    try:
        up = socket.create_connection((host, port), timeout=10)
    except OSError:
        conn.close()
        return
    threading.Thread(target=pipe, args=(up, conn), daemon=True).start()
    pipe(conn, up)


def catch_all():
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("0.0.0.0", CATCH_ALL))
    s.listen(128)
    while True:
        conn, (src, _) = s.accept()
        threading.Thread(target=catch, args=(conn, src), daemon=True).start()


class Capture:
    def running(self):
        for _, _, ip in NETS:
            threading.Thread(target=dns, args=(ip,), daemon=True).start()
        threading.Thread(target=catch_all, daemon=True).start()

    def request(self, flow: http.HTTPFlow):
        tls = flow.client_conn.tls_established
        host = flow.client_conn.sni or flow.request.host_header or ""
        host = host.rsplit(":", 1)[0] if not host.endswith("]") else host
        flow.request.scheme = "https" if tls else "http"
        flow.request.host = host
        flow.request.port = flow.client_conn.sockname[1]
        flow.metadata["holt"] = {"container": container(flow.client_conn.peername[0]), "host": host}
        if not forwarded(host):
            flow.response = http.Response.make(502, b"holt capture: not forwarded\n", {"Content-Type": "text/plain"})
            self.log(flow, "refused", 502)

    def response(self, flow: http.HTTPFlow):
        if "holt" in flow.metadata and not flow.metadata.get("logged"):
            self.log(flow, "forwarded", flow.response.status_code)

    def error(self, flow: http.HTTPFlow):
        if "holt" in flow.metadata and not flow.metadata.get("logged"):
            self.log(flow, "failed", 0)

    def log(self, flow, decision, status):
        m = flow.metadata["holt"]
        flow.metadata["logged"] = True
        write(container=m["container"], host=m["host"], port=flow.request.port, method=flow.request.method,
              path=flow.request.path, status=status, decision=decision)

    def tls_failed_client(self, data):
        # The container does not trust capture's CA: the name is known, the request is not.
        c = data.context.client
        write(container=container(c.peername[0]), host=c.sni or "", port=c.sockname[1], method="TLS", decision="refused")


addons = [Capture()]
