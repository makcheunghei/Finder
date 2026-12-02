"""Rebuild notices for the browser distribution embedded by swaggo/files v1.0.1."""
import base64
from concurrent.futures import ThreadPoolExecutor
import hashlib
import io
import json
from pathlib import Path
import re
import tarfile
from urllib.request import urlopen

# swaggo/files v1.0.1 records this swagger-ui submodule commit. Its embedded JS
# files match swagger-ui-dist 4.15.5. The upstream lock is npm lockfile v2.
COMMIT = "118ea1329c0948f4f7d5aa6a7776a11c84df5b13"
LOCK_SHA256 = "e70cbad504e3c28fbd184bbe08154e9c963d56862cb1817d93f10ea677c1513f"
DIST_INTEGRITY = "sha512-V3eIa28lwB6gg7/wfNvAbjwJYmDXy1Jo1POjyTzlB6wPcHiGlRxq39TSjYGVjQrUSAzpv+a7nzp7mDxgNy57xA=="
OUTPUT = Path(__file__).resolve().parent / "swagger-ui"
LEGAL_FILE = re.compile(r"^(?:licen[cs]es?|notice|copyright|copying|patents)(?:[._ -][\w .-]+)?$", re.I)


def download(url):
    with urlopen(url, timeout=60) as reply:
        return reply.read()


def package(url, integrity):
    if not url.startswith("https://registry.npmjs.org/"):
        raise ValueError("Expected an npm registry URL")
    data = download(url)
    algorithm, digest = integrity.split("-", 1)
    if base64.b64encode(hashlib.new(algorithm, data).digest()).decode() != digest:
        raise ValueError("Package integrity mismatch: " + url)
    return tarfile.open(fileobj=io.BytesIO(data))


def collect(item):
    location, metadata = item
    texts = {}
    with package(metadata["resolved"], metadata["integrity"]) as archive:
        for member in archive:
            if not member.isfile():
                continue
            name = member.name.partition("/")[2]
            if LEGAL_FILE.fullmatch(Path(name).name) and Path(name).suffix.lower() not in {".js", ".map", ".ts"}:
                texts[name] = archive.extractfile(member).read()
        if not texts:
            # Preserve the pinned license declaration and author credits if the
            # published package has no standalone license file.
            texts["package.json"] = archive.extractfile("package/package.json").read()
            for member in archive.getmembers():
                if member.isfile() and member.name.lower() in ("package/readme", "package/readme.md", "package/readme.txt"):
                    texts[member.name.partition("/")[2]] = archive.extractfile(member).read()
    if not texts:
        raise ValueError("No upstream notice or README for " + location)
    return location, metadata["version"], texts


def main():
    raw = download("https://raw.githubusercontent.com/swagger-api/swagger-ui/" + COMMIT + "/package-lock.json")
    if hashlib.sha256(raw).hexdigest() != LOCK_SHA256:
        raise ValueError("Upstream lockfile mismatch")
    lock = json.loads(raw)["packages"]
    used = set()
    with package("https://registry.npmjs.org/swagger-ui-dist/-/swagger-ui-dist-4.15.5.tgz", DIST_INTEGRITY) as dist:
        OUTPUT.mkdir(exist_ok=True)
        for name in ("LICENSE", "NOTICE"):
            (OUTPUT / name).write_bytes(dist.extractfile("package/" + name).read())
        for member in dist:
            if not member.isfile() or not member.name.endswith(".map"):
                continue
            for source in json.load(dist.extractfile(member))["sources"]:
                _, separator, suffix = source.partition("/node_modules/")
                if not separator:
                    continue
                path = "node_modules/" + suffix
                while path not in lock and "/" in path:
                    path = path.rsplit("/", 1)[0]
                if path not in lock:
                    raise ValueError("Missing package for " + source)
                used.add(path)
    chunks = []
    with ThreadPoolExecutor(max_workers=8) as pool:
        for location, version, texts in pool.map(collect, [(key, lock[key]) for key in sorted(used)]):
            for file, data in sorted(texts.items()):
                chunks.extend([f"\n===== {location} @ {version} / {file} =====\n\n".encode(), data, b"\n"])
    (OUTPUT / "BUNDLED-NOTICES.txt").write_bytes(b"".join(chunks))
    print("Collected notices for", len(used), "packages from the pinned Swagger UI source maps.")


if __name__ == "__main__":
    main()
