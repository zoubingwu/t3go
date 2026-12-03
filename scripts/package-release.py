"""Cross-build and archive the default binary for one GitHub Actions matrix target."""

import os
from pathlib import Path
import subprocess
import sys
import tarfile
from tempfile import TemporaryDirectory
from zipfile import ZipFile, ZIP_DEFLATED

system, arch, destination = sys.argv[1:]
env = dict(os.environ, GOOS=system, GOARCH=arch, CGO_ENABLED="0")
output = Path(destination).resolve()
output.mkdir(parents=True, exist_ok=True)
version = Path("VERSION").read_text().strip()
stem = f"t3go_{version}_{system}_{arch}"

with TemporaryDirectory() as directory:
    stage = Path(directory)
    binary = stage / ("t3go.exe" if system == "windows" else "t3go")
    subprocess.run(["make", "build", f"OUTPUT={binary}"], env=env, check=True)
    if (system, arch) == tuple(subprocess.check_output(["go", "env", "GOHOSTOS", "GOHOSTARCH"], text=True).split()):
        banner = subprocess.check_output([binary, "--version"], text=True).strip()
        if banner != f"t3go v{version}":
            sys.exit(f"Unexpected binary version: {banner}")

    goroot = subprocess.check_output(["go", "env", "GOROOT"], text=True).strip()
    licenses = [("Go runtime", Path(goroot) / "LICENSE"),
                ("T3 Code", Path("internal/server/mobilelinks/LICENSE"))]
    fmt = "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}"
    modules = subprocess.check_output(["go", "list", "-deps", "-f", fmt, "."], env=env, text=True)
    for row in sorted(set(modules.splitlines()) - {""}):
        name, revision, root = row.split(" ", 2)
        files = sorted(p for p in Path(root).iterdir() if p.is_file() and
                       p.name.lower().startswith(("license", "licence", "notice", "copying", "third_party", "third-party")))
        if not files:
            sys.exit(f"Missing third-party notice for {name}")
        licenses.extend((f"{name} {revision}", p) for p in files)
    notices = stage / "THIRD_PARTY_NOTICES.txt"
    notices.write_text("\n\n".join(f"{name}/{path.name}\n\n{path.read_text()}" for name, path in licenses))

    if system == "windows":
        with ZipFile(output / f"{stem}.zip", "w", ZIP_DEFLATED) as archive:
            for item in (binary, notices):
                archive.write(item, item.name)
    else:
        with tarfile.open(output / f"{stem}.tar.gz", "w:gz") as archive:
            for item in (binary, notices):
                archive.add(item, item.name)
