"""Package the built web client into one reproducible gzip-compressed tar archive."""
import gzip
import io
from pathlib import Path
import sys
import tarfile

web = Path(__file__).resolve().parent
root = Path(sys.argv[1])
files = {p.relative_to(root).as_posix(): p.read_bytes() for p in root.rglob("*") if p.is_file()}
assert "index.html" in files
version = (web.parent / "UPSTREAM_VERSION").read_text().strip()
files["ui/licenses.txt"] += f"\nT3 Code frontend v{version}\n".encode() + (web / "UPSTREAM-LICENSE").read_bytes()
size = sum(map(len, files.values()))
if size > 10_000_000:
    sys.exit(f"Web assets exceed 10 MB before compression: {size:,} bytes")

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
