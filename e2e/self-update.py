"""Exercise the installed CLI against a local release server."""
import hashlib
import subprocess
import tarfile
import threading
import zipfile
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory


class ReleaseServer(SimpleHTTPRequestHandler):
    def do_HEAD(self):
        if self.path == "/latest":
            self.send_response(302)
            self.send_header("Location", "/tag/v0.1.1")
            self.end_headers()
        else:
            super().do_HEAD()

    def log_message(self, *args):
        pass


def exercise(root, url):
    system, arch = subprocess.check_output(["go", "env", "GOOS", "GOARCH"], text=True).split()
    name = "t3go.exe" if system == "windows" else "t3go"
    installed = root / name
    release = root / "download/v0.1.1"
    release.mkdir(parents=True)
    candidate = release / name
    for binary, version in [(installed, "0.1.0"), (candidate, "0.1.1")]:
        flags = f"-s -w -X main.version={version} -X t3go/internal/server.releasesURL={url}"
        subprocess.run(["go", "build", "-ldflags", flags, "-o", binary, "."], check=True)

    def cli(*args, success=True):
        proc = subprocess.run([installed, *args], capture_output=True, text=True, timeout=90)
        assert (proc.returncode == 0) == success, (args, proc.stdout, proc.stderr)
        return proc.stdout + proc.stderr

    stem = f"t3go_0.1.1_{system}_{arch}"
    if system == "windows":
        asset = release / (stem + ".zip")
        with zipfile.ZipFile(asset, "w", zipfile.ZIP_DEFLATED, compresslevel=1) as archive:
            archive.write(candidate, name)
    else:
        asset = release / (stem + ".tar.gz")
        with tarfile.open(asset, "w:gz", compresslevel=1) as archive:
            archive.add(candidate, name)

    sums = release / "SHA256SUMS"
    sums.write_bytes(f"{'0' * 64}  {asset.name}\n".encode())
    assert "SHA-256" in cli("update", success=False)
    assert cli("--version").strip() == "t3go v0.1.0"
    with asset.open("rb") as stream:
        digest = hashlib.file_digest(stream, "sha256").hexdigest()
    sums.write_bytes(f"{digest}  {asset.name}\n".encode())
    assert "Updated" in cli("update")
    assert cli("--version").strip() == "t3go v0.1.1"
    assert "Already running" in cli("update", "0.1.1")
    assert "--allow-downgrade" in cli("update", "v0.1.0", success=False)
    print(f"{system}/{arch}: checksum failure preserved the old CLI; verified upgrade succeeded.")


with TemporaryDirectory() as directory:
    root = Path(directory)
    handler = partial(ReleaseServer, directory=directory)
    with ThreadingHTTPServer(("127.0.0.1", 0), handler) as server:
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            exercise(root, f"http://127.0.0.1:{server.server_port}")
        finally:
            server.shutdown()
