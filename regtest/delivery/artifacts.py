#!/usr/bin/env python3
# replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
# Copyright 2017-2026 SIGNAL18 CLOUD SAS
# This source code is licensed under the GNU General Public License, version 3.
#
# artifacts.py: list, and extract the plugin files of, a published artifact without
# installing or running it (delivery end-to-end test, #2522). Standard library only.
#
#   artifacts.py list    <artifact>            one path per line, "<path>\t<size>"
#   artifacts.py extract <artifact> <out-dir>  the same list, and writes every file of repman's
#                                              plugins/ (and plugin-signing.pub) into <out-dir>
#                                              (one download for both)
#
# <artifact>: a container image "docker://<registry>/<repo>:<tag>" (Docker Hub when no
# registry, linux/amd64 of a multi-arch index), or a local or https file: .deb, .rpm,
# .tar.gz/.tgz, .tar, .zip. Registry credentials, when the image is private:
# DLV_REGISTRY_USER / DLV_REGISTRY_PASSWORD (never printed).
import base64
import gzip
import io
import json
import lzma
import os
import struct
import sys
import tarfile
import tempfile
import urllib.error
import urllib.parse
import urllib.request
import zipfile

ARCH = os.environ.get("DLV_ARCH", "amd64")


def http_get(url, headers=None, stream=False):
    req = urllib.request.Request(url, headers=headers or {})
    resp = urllib.request.urlopen(req, timeout=300)
    return resp if stream else resp.read()


def fetch_to_file(src):
    """A local path is used as is; an https URL is downloaded to a temp file."""
    if src.startswith("http://") or src.startswith("https://"):
        hdr = {}
        tok = os.environ.get("DLV_DOWNLOAD_TOKEN")
        if tok:
            hdr["PRIVATE-TOKEN"] = tok
        fd, path = tempfile.mkstemp(prefix="dlv-art-")
        with os.fdopen(fd, "wb") as out, http_get(src, hdr, stream=True) as r:
            while True:
                b = r.read(1 << 20)
                if not b:
                    break
                out.write(b)
        return path, True
    return src, False


# ---------------------------------------------------------------- container images
def parse_image(ref):
    ref = ref[len("docker://"):] if ref.startswith("docker://") else ref
    first = ref.split("/", 1)[0]
    if "/" in ref and ("." in first or ":" in first or first == "localhost"):
        registry, rest = ref.split("/", 1)
    else:
        registry, rest = "registry-1.docker.io", ref
        if "/" not in rest:
            rest = "library/" + rest
    if "@" in rest:
        repo, tag = rest.split("@", 1)
    elif ":" in rest.rsplit("/", 1)[-1]:
        repo, tag = rest.rsplit(":", 1)
    else:
        repo, tag = rest, "latest"
    return registry, repo, tag


def registry_token(registry, repo, challenge):
    # WWW-Authenticate: Bearer realm="...",service="...",scope="..."
    params = {}
    for part in challenge[len("Bearer "):].split(","):
        if "=" in part:
            k, v = part.split("=", 1)
            params[k.strip()] = v.strip().strip('"')
    q = {"service": params.get("service", ""), "scope": params.get("scope", "repository:%s:pull" % repo)}
    url = params["realm"] + "?" + urllib.parse.urlencode(q)
    hdr = {}
    user, pw = os.environ.get("DLV_REGISTRY_USER"), os.environ.get("DLV_REGISTRY_PASSWORD")
    if user and pw:
        hdr["Authorization"] = "Basic " + base64.b64encode(("%s:%s" % (user, pw)).encode()).decode()
    body = json.loads(http_get(url, hdr))
    return body.get("token") or body.get("access_token")


class Registry:
    def __init__(self, ref):
        self.registry, self.repo, self.tag = parse_image(ref)
        self.token = None

    def get(self, path, accept=None, stream=False):
        url = "https://%s/v2/%s/%s" % (self.registry, self.repo, path)
        for _ in range(2):
            hdr = {}
            if accept:
                hdr["Accept"] = accept
            if self.token:
                hdr["Authorization"] = "Bearer " + self.token
            try:
                return http_get(url, hdr, stream)
            except urllib.error.HTTPError as e:
                if e.code == 401 and not self.token:
                    self.token = registry_token(self.registry, self.repo, e.headers.get("WWW-Authenticate", ""))
                    continue
                raise
        raise RuntimeError("registry refused %s" % url)

    def layers(self):
        accept = ",".join([
            "application/vnd.oci.image.index.v1+json",
            "application/vnd.docker.distribution.manifest.list.v2+json",
            "application/vnd.oci.image.manifest.v1+json",
            "application/vnd.docker.distribution.manifest.v2+json",
        ])
        m = json.loads(self.get("manifests/" + self.tag, accept))
        if "manifests" in m:
            pick = [d for d in m["manifests"]
                    if d.get("platform", {}).get("os") == "linux" and d.get("platform", {}).get("architecture") == ARCH]
            if not pick:
                raise RuntimeError("no linux/%s image in %s" % (ARCH, self.tag))
            m = json.loads(self.get("manifests/" + pick[0]["digest"], accept))
        return [l["digest"] for l in m["layers"]]


def image_files(ref, extract_dir=None):
    """The image's final file system (whiteouts applied): {path: size}."""
    reg = Registry(ref)
    files = {}
    extracted = {}
    for digest in reg.layers():
        with reg.get("blobs/" + digest, stream=True) as r:
            with tarfile.open(fileobj=r, mode="r|*") as t:
                for m in t:
                    p = m.name.lstrip("./")
                    base = os.path.basename(p)
                    d = os.path.dirname(p)
                    if base == ".wh..wh..opq":
                        for k in [k for k in files if k.startswith(d + "/")]:
                            del files[k]
                        continue
                    if base.startswith(".wh."):
                        gone = os.path.join(d, base[4:])
                        for k in [k for k in files if k == gone or k.startswith(gone + "/")]:
                            del files[k]
                        continue
                    if m.isfile() or m.issym():
                        files[p] = m.size
                        if extract_dir and m.isfile() and is_plugin_file(p):
                            extracted[p] = t.extractfile(m).read()
    if extract_dir:
        for p, data in extracted.items():
            if p in files:
                write_plugin_file(extract_dir, p, data)
    return files


# ---------------------------------------------------------------- packages and archives
def ar_members(f):
    if f.read(8) != b"!<arch>\n":
        raise RuntimeError("not a deb (ar) file")
    while True:
        hdr = f.read(60)
        if len(hdr) < 60:
            return
        name = hdr[0:16].decode().strip().rstrip("/")
        size = int(hdr[48:58].decode().strip())
        data = f.read(size)
        if size % 2:
            f.read(1)
        yield name, data


def deb_tar(path):
    with open(path, "rb") as f:
        for name, data in ar_members(f):
            if name.startswith("data.tar"):
                if name.endswith(".zst"):
                    raise RuntimeError("zstd-compressed deb payload: not readable with the standard library")
                return tarfile.open(fileobj=io.BytesIO(data), mode="r:*")
    raise RuntimeError("no data.tar in deb")


def rpm_payload(path):
    with open(path, "rb") as f:
        data = f.read()
    off = 96  # lead
    for i in range(2):  # signature header, then main header
        if data[off:off + 3] != b"\x8e\xad\xe8":
            raise RuntimeError("bad rpm header")
        nindex, hsize = struct.unpack(">II", data[off + 8:off + 16])
        off += 16 + nindex * 16 + hsize
        if i == 0:
            off = (off + 7) & ~7
    payload = data[off:]
    if payload[:2] == b"\x1f\x8b":
        return gzip.decompress(payload)
    if payload[:6] == b"\xfd7zXZ\x00":
        return lzma.decompress(payload)
    raise RuntimeError("rpm payload compression not readable with the standard library (zstd?)")


def cpio_entries(raw):
    off = 0
    while off < len(raw):
        if raw[off:off + 6] not in (b"070701", b"070702"):
            raise RuntimeError("bad cpio entry")
        h = raw[off:off + 110]
        mode = int(h[14:22], 16)
        size = int(h[54:62], 16)
        nsize = int(h[94:102], 16)
        name = raw[off + 110:off + 110 + nsize - 1].decode()
        off = (off + 110 + nsize + 3) & ~3
        body = raw[off:off + size]
        off = (off + size + 3) & ~3
        if name == "TRAILER!!!":
            return
        yield name, mode, body


def archive_files(src, extract_dir=None):
    path, tmp = fetch_to_file(src)
    files = {}
    try:
        low = src.lower().split("?")[0]
        if low.endswith(".rpm"):
            for name, mode, body in cpio_entries(rpm_payload(path)):
                p = name.lstrip("./")
                if (mode & 0o170000) in (0o100000, 0o120000):
                    files[p] = len(body)
                    if extract_dir and (mode & 0o170000) == 0o100000 and is_plugin_file(p):
                        write_plugin_file(extract_dir, p, body)
        elif low.endswith(".zip"):
            with zipfile.ZipFile(path) as z:
                for i in z.infolist():
                    if not i.is_dir():
                        files[i.filename] = i.file_size
                        if extract_dir and is_plugin_file(i.filename):
                            write_plugin_file(extract_dir, i.filename, z.read(i))
        else:
            t = deb_tar(path) if low.endswith(".deb") else tarfile.open(path, "r:*")
            with t:
                for m in t:
                    p = m.name.lstrip("./")
                    if m.isfile() or m.issym():
                        files[p] = m.size
                        if extract_dir and m.isfile() and is_plugin_file(p):
                            write_plugin_file(extract_dir, p, t.extractfile(m).read())
    finally:
        if tmp:
            os.unlink(path)
    return files


# ---------------------------------------------------------------- plugin files
def is_plugin_file(p):
    """A file of repman's plugins/ directory (binary, .sig, manifest) or the signing public
    key; never the GUI's JavaScript dependencies (node_modules has its own plugins/)."""
    parts = p.split("/")
    if "node_modules" in parts or any(x.startswith("dashboard") for x in parts):
        return False
    return len(parts) >= 2 and parts[-2] == "plugins" or parts[-1] == "plugin-signing.pub"


def write_plugin_file(out_dir, p, data):
    os.makedirs(out_dir, exist_ok=True)
    with open(os.path.join(out_dir, os.path.basename(p)), "wb") as f:
        f.write(data)


def files_of(artifact, extract_dir=None):
    if artifact.startswith("docker://"):
        return image_files(artifact, extract_dir)
    return archive_files(artifact, extract_dir)


def main():
    if len(sys.argv) < 3 or sys.argv[1] not in ("list", "extract"):
        sys.stderr.write(__doc__ if __doc__ else "usage: artifacts.py list|extract <artifact> [out-dir]\n")
        sys.exit(2)
    cmd, art = sys.argv[1], sys.argv[2]
    try:
        files = files_of(art, sys.argv[3] if cmd == "extract" else None)
        for p, s in sorted(files.items()):
            print("%s\t%s" % (p, s))
    except Exception as e:  # one line, the caller turns it into a FAIL with its evidence
        sys.stderr.write("artifacts.py: %s: %s\n" % (art, e))
        sys.exit(1)


if __name__ == "__main__":
    main()
