"""Package the built web client into one reproducible gzip-compressed tar archive."""
import gzip
import io
import json
from pathlib import Path
import sys
import tarfile

web = Path(__file__).resolve().parent
root = Path(sys.argv[1])
files = {p.relative_to(root).as_posix(): p.read_bytes() for p in root.rglob("*") if p.is_file()}
if "index.html" not in files:
    sys.exit("Missing web entry point")
if any(Path(name).suffix.lower() in {".woff", ".woff2", ".otf", ".ttf", ".ttc", ".eot"} for name in files):
    sys.exit("The embedded UI uses system fonts")

manifest_name = "third-party-licenses.json"
manifest = json.loads(files[manifest_name])
manifest["entries"].append({
    "bundles": ["web"], "kind": "custom", "license": "MIT", "name": "T3 Code",
    "noticeText": (web / "UPSTREAM-LICENSE").read_text(),
    "sourceUrl": "https://github.com/pingdotgg/t3code",
    "version": (web.parent / "UPSTREAM_VERSION").read_text().strip(),
})
files[manifest_name] = json.dumps(manifest, ensure_ascii=False, separators=(",", ":")).encode()
size = sum(map(len, files.values()))

output = io.BytesIO()
with gzip.GzipFile(fileobj=output, mode="wb", mtime=0) as compressed:
    with tarfile.open(fileobj=compressed, mode="w|", format=tarfile.USTAR_FORMAT) as archive:
        for name, data in sorted(files.items()):
            entry = tarfile.TarInfo(name)
            entry.size = len(data)
            archive.addfile(entry, io.BytesIO(data))

target = web.parent / "internal/web/client.tar.gz"
target.write_bytes(output.getvalue())
print(f"Web assets: {size} bytes raw, {target.stat().st_size} bytes embedded.")
