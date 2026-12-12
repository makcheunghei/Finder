"""Round-trip local files through a disposable Finder process. Requires 7zz.

Optional --rar samples are compared byte-for-byte with unrar without writing
untrusted paths. No live workspace or external listener is used.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import secrets
import socket
import struct
import subprocess
import tarfile
import tempfile
import time
import urllib.parse
import urllib.request
import uuid
import zipfile
import zlib


def rar4(entries):
    def block(kind, flags, body):
        payload = struct.pack("<BHH", kind, flags, len(body) + 7) + body
        return struct.pack("<H", zlib.crc32(payload) & 65535) + payload
    data = b"Rar!\x1a\x07\0" + block(0x73, 0, bytes(6))
    for path, content in entries.items():
        name = path.replace("/", "\\").encode("ascii")
        body = struct.pack("<IIBIIBBHI", len(content), len(content), 2, zlib.crc32(content),
                           0x58210000, 20, 0x30, len(name), 32)
        data += block(0x74, 0x8000, body + name) + content
    return data + block(0x7b, 0x4000, b"")


def fixtures(root):
    seed = root / "seed"
    seed.mkdir()
    entries = {"Guide.txt": b"Guide 1\n", "Notes/Readme.txt": b"Hello World\n"}
    for name, data in entries.items():
        path = seed / name
        path.parent.mkdir(exist_ok=True)
        path.write_bytes(data)
    (root / "Atlas.rar").write_bytes(rar4(entries))
    with zipfile.ZipFile(root / "Atlas.zip", "w", zipfile.ZIP_DEFLATED) as z:
        for name, data in entries.items():
            z.writestr(name, data)
    for ext in ["tar", "tgz", "tar.gz"]:
        with tarfile.open(root / ("Atlas." + ext), "w" if ext == "tar" else "w:gz") as tar:
            for name in entries:
                tar.add(seed / name, name)
    subprocess.run(["7zz", "a", str(root / "Atlas.7z"), "Guide.txt", "Notes"],
                   cwd=seed, check=True, stdout=subprocess.DEVNULL)
    return entries


def verify(base, username, password, root, formats):
    def call(route, body=None, **headers):
        req = urllib.request.Request(base + "/api/" + route,
            data=None if body is None else json.dumps(body).encode(),
            headers={"Content-Type": "application/json", **headers})
        with urllib.request.urlopen(req, timeout=30) as response:
            return response.read()
    token = call("auth/login?session=native&username=" + username, {},
                 **{"X-Password": urllib.parse.quote(password, safe="")}).decode().strip()

    def api(route, body=None):
        return json.loads(call(route, body, Authorization="Bearer " + token))

    results = {}
    for archive, expected in formats.items():
        parent = root / "files" / archive.name.replace(".", "-")
        parent.mkdir()
        original = archive.read_bytes()
        src = parent / archive.name
        src.write_bytes(original)
        folder = "/" + parent.name
        loc = folder + "/" + archive.name
        listing = api("finder/archive?" + urllib.parse.urlencode({"source": "Demo", "path": loc}))
        assert {x["path"]: x["size"] for x in listing["entries"] if not x["directory"]} == {
            k: len(v) for k, v in expected.items()}, listing
        assert listing["totalSize"] == sum(map(len, expected.values()))
        assert list(parent.iterdir()) == [src]
        results[archive.name] = {}
        (parent / "Destination").mkdir()
        for mode, suffix in (("named", "/Atlas"), ("selected", "/Destination"), ("here", "")):
            item = dict(fromSource="Demo", fromPath=loc, toSource="Demo", toPath=folder + suffix, directory=True)
            if mode != "named":
                item["existingDirectory"] = True
            request = dict(requestId=str(uuid.uuid4()), kind="extract", items=[item], autoName=mode == "named")
            job = api("finder/jobs", request)
            for _ in range(300):
                job = api("finder/jobs/" + job["id"])
                if job["state"] in ("completed", "failed"):
                    break
                time.sleep(0.05)
            assert job["state"] == "completed" and job["undoable"], job
            output = parent / suffix.strip("/")
            assert src.read_bytes() == original
            for name, content in expected.items():
                assert (output / name).read_bytes() == content, (archive, name)
            assert not list((root / "stage").iterdir())
            results[archive.name][mode] = len(expected)
    return results


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", required=True, type=Path)
    parser.add_argument("--rar", action="append", type=Path, default=[])
    parser.add_argument("--fixtures", type=Path, help="reuse existing Atlas samples on Linux")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as work:
        root = Path(work)
        (root / "files").mkdir()
        samples = args.fixtures or root
        if not args.fixtures:
            fixtures(root)
        expected = {"Guide.txt": b"Guide 1\n", "Notes/Readme.txt": b"Hello World\n"}
        formats = {samples / ("Atlas." + ext): expected for ext in ("zip", "rar", "7z", "tar", "tgz", "tar.gz")}
        for rar in args.rar:
            names = subprocess.check_output(["unrar", "lb", str(rar)], text=True).splitlines()
            assert all(not n.startswith(("/", "-")) and ".." not in n.split("/") for n in names)
            formats[rar] = {n: subprocess.check_output(["unrar", "p", "-inul", str(rar), n]) for n in names
                            if not n.endswith("/") and not any(other.startswith(n + "/") for other in names)}
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            addr = "127.0.0.1:" + str(s.getsockname()[1])
        password = secrets.token_urlsafe(28)
        cfg = dict(listen=addr, baseURL="/", database=str(root / "finder.sqlite"),
                   sources=[dict(name="Demo", files=str(root / "files"), trash=str(root / "trash"))],
                   bootstrapAdmin=dict(username="admin", passwordEnv="QA_PASSWORD"))
        config = root / "config.json"
        config.write_text(json.dumps(cfg))
        server = subprocess.Popen([args.binary.resolve(), "-config", config], cwd=work,
                                  env={**os.environ, "QA_PASSWORD": password})
        try:
            base = "http://" + addr
            for _ in range(100):
                if server.poll() is not None:
                    raise RuntimeError("server exited")
                try:
                    with urllib.request.urlopen(base + "/health", timeout=1):
                        break
                except OSError:
                    time.sleep(.1)
            result = verify(base, "admin", password, root, formats)
            print(json.dumps(dict(binary=hashlib.sha256(args.binary.read_bytes()).hexdigest(), passed=result), indent=2))
        finally:
            server.terminate()
            server.wait(timeout=15)


if __name__ == "__main__":
    main()
