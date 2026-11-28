#!/usr/bin/env python3
# Minecraft Java "server list ping" (status handshake). Usage: mc-status.py HOST PORT
import socket, struct, json, sys, time
host, port = sys.argv[1], int(sys.argv[2])
def varint(n):
    out = b""
    while True:
        b = n & 0x7F; n >>= 7
        out += bytes([b | (0x80 if n else 0)])
        if not n: return out
def read_varint(s):
    n = shift = 0
    while True:
        b = s.recv(1)[0]; n |= (b & 0x7F) << shift; shift += 7
        if not b & 0x80: return n
def packet(data): return varint(len(data)) + data
t0 = time.time()
s = socket.create_connection((host, port), timeout=5)
h = host.encode()
s.sendall(packet(b"\x00" + varint(772) + varint(len(h)) + h + struct.pack(">H", port) + varint(1)))
s.sendall(packet(b"\x00"))
read_varint(s); read_varint(s); length = read_varint(s)
data = b""
while len(data) < length: data += s.recv(length - len(data))
status = json.loads(data)
s.sendall(packet(b"\x01" + struct.pack(">q", 1234)))
read_varint(s); s.recv(9)
desc = status.get("description"); desc = desc.get("text", desc) if isinstance(desc, dict) else desc
print(f"version: {status['version']['name']} (protocol {status['version']['protocol']})")
print(f"players: {status['players']['online']}/{status['players']['max']}")
print(f"motd: {desc!r}")
print(f"round trip incl. ping: {(time.time()-t0)*1000:.0f} ms")
