#!/usr/bin/env python3
"""The source archive released beside the Windows zip.

sources.json lists what is inside the zip's third-party binaries and where the
source of each part is. This script holds that list against the zip itself,
against the record of our ffmpeg build and against the version lists the other
builders publish, then downloads every source, checks it against its pin and
packs the archive. Anything it cannot account for stops it, and so does DVD or
Blu-ray code anywhere in the zip.

    sources.py check <zip>
    sources.py pack  <zip> <version> <out.tar.gz>
    sources.py ffmpeg-cache-name         the file build-ffmpeg.sh caches its build as
    sources.py ffmpeg-inputs <dir>       the source archives that build compiles

TIDECOMB_WIN_CACHE holds the tool downloads of fetch-tools.sh, and
TIDECOMB_WIN_SOURCES the sources (both under .cache/ by default).

A source is pinned by one of:
    {"url": ..., "sha256": ...}
    {"git": ..., "commit": ...}         the full commit hash is the pin; its
                                        submodules are fetched at the commits it
                                        records, except "skip_submodules"
    {"cargo_lock": "path/Cargo.lock"}   every crate in that lock of the source
                                        listed before it, by the lock's SHA-256

FFmpeg itself is "defined_in" packaging/ffmpeg/ffmpeg.conf, which every platform's
build shares: its version and source are filled in from there.
"""

import fnmatch
import hashlib
import io
import json
import os
import pathlib
import posixpath
import re
import shutil
import subprocess
import sys
import tarfile
import zipfile

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parent.parent
sys.dont_write_bytecode = True
sys.path.insert(0, str(ROOT / "scripts" / "image-sources"))
sys.path.insert(0, str(ROOT / "packaging" / "ffmpeg"))

import definition  # noqa: E402  (packaging/ffmpeg)

TOOL_CACHE = pathlib.Path(os.environ.get("TIDECOMB_WIN_CACHE") or ROOT / ".cache" / "windows-tools")
CACHE = pathlib.Path(os.environ.get("TIDECOMB_WIN_SOURCES") or ROOT / ".cache" / "windows-sources")
RELEASES = "https://github.com/tidecomb/tidecomb-server/releases/tag/v{version}"
# GitHub's limit for one release asset.
ASSET_LIMIT = 2 * 1024 ** 3
# No DVD or Blu-ray library ships in anything of ours (TC-0207): the same names
# the container image and the DMG are searched for.
DISC_LIBRARIES = re.compile(rb"libdvd|dvdcss|dvdread|dvdnav|libbluray|libaacs|libbdplus|dvdcpxm", re.I)


def die(message):
    sys.exit(f"sources: {message}")


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def file_sha256(path):
    with open(path, "rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


# --- our ffmpeg build ----------------------------------------------------------

# The parts of the shared definition that go into this build's configure line.
FFMPEG_FEATURES = ("FFMPEG_WINDOWS", "FFMPEG_BASE", "FFMPEG_LIBS")


def ffmpeg_components(manifest):
    """The components build.sh compiles, by the name it knows each by."""
    return {c["build"]: c for c in manifest["components"] if "build" in c}


def ffmpeg_cache_name(manifest):
    """Covers the recipe and every pin, so a change to any of them builds again."""
    digest = hashlib.sha256()
    for name in ("Dockerfile", "build.sh"):
        digest.update((HERE / "ffmpeg" / name).read_bytes())
    for build, c in sorted(ffmpeg_components(manifest).items()):
        digest.update(json.dumps([build, c["sources"]], sort_keys=True).encode())
    shared = definition.load()
    digest.update(json.dumps([shared[k] for k in FFMPEG_FEATURES]).encode())
    return f"ffmpeg-{shared['FFMPEG_VERSION']}-win64-{digest.hexdigest()[:16]}.zip"


def ffmpeg_inputs(manifest, directory):
    for build, c in ffmpeg_components(manifest).items():
        name, path, _ = fetch(c)[0]
        compression = name.rsplit(".", 1)[-1]
        shutil.copyfile(path, pathlib.Path(directory) / f"{build}.tar.{compression}")


def check_ffmpeg_build(manifest, files):
    """What the build recorded about itself against what sources.json says."""
    record = files.get("bin/ffmpeg/BUILDINFO.txt", b"").decode().splitlines()
    if not record:
        die("the zip has no bin/ffmpeg/BUILDINFO.txt")
    lines = {}
    for line in record:
        key, _, value = line.partition(" ")
        lines.setdefault(key, []).append(value)
    installed = dict(value.split(" ", 1) for value in lines.get("package", []))
    for c in manifest["components"]:
        if "package" in c:
            package, version = c["package"]
            if installed.get(package) != version:
                die(f"ffmpeg was built with {package} {installed.get(package)}, sources.json has the "
                    f"source of {version}")
        if "built_using" in c and lines.get("built-using") != [c["built_using"]]:
            die(f"the GCC runtime in ffmpeg is built from {lines.get('built-using')}, "
                f"sources.json has {c['built_using']}")
    words = " ".join(lines.get("configure", [])).split()
    if "--disable-autodetect" not in words:
        die("ffmpeg was configured without --disable-autodetect, so it may hold unlisted libraries")
    enabled = [w.removeprefix("--enable-") for w in words
               if re.fullmatch(r"--enable-(lib\w+|zlib|bzlib|lzma|iconv)", w)]
    compare(manifest, "configure", dict.fromkeys(enabled), "ffmpeg's configure line")
    shared = definition.load()
    missing = [w for k in FFMPEG_FEATURES for w in shared[k].split() if w not in words]
    if missing:
        die(f"ffmpeg was configured without {' '.join(missing)}, which ffmpeg.conf asks for")
    for name in ("ffmpeg.exe", "ffprobe.exe"):
        if f"FFmpeg version {shared['FFMPEG_VERSION']}\0".encode() not in files.get(f"bin/ffmpeg/{name}", b""):
            die(f"{name} is not version {shared['FFMPEG_VERSION']}, which ffmpeg.conf names")


# --- the manifest and the zip ------------------------------------------------

def load_manifest():
    manifest = json.loads((HERE / "sources.json").read_text())
    for c in manifest["components"]:
        if "defined_in" in c:
            shared = definition.load()
            c["version"] = shared["FFMPEG_VERSION"]
            c["sources"] = [{"url": shared["FFMPEG_URL"], "sha256": shared["FFMPEG_SHA256"]}]
        label = f"{c.get('group')}/{c.get('name')}"
        for key in ("group", "name", "version", "license"):
            if not c.get(key):
                die(f"{label}: sources.json gives no {key}")
        if not c.get("sources") and not c.get("source_not_needed"):
            die(f"{label}: no source, and no source_not_needed reason")
    return manifest


def fetch_tools_pins():
    """NAME_VER and NAME_SHA of fetch-tools.sh."""
    text = (HERE / "fetch-tools.sh").read_text()
    return dict(re.findall(r"^([A-Z0-9]+_(?:VER|SHA))=([^\s#]+)", text, re.M))


def cached_download(name):
    path = TOOL_CACHE / name
    if not path.is_file():
        die(f"{path} is missing; run 'task windows:deps' first")
    return path


def check_downloads(manifest):
    """The list describes exactly the downloads fetch-tools.sh pins."""
    pins = fetch_tools_pins()
    listed = {d["pin"] for d in manifest["downloads"]}
    wanted = {name[:-4] for name in pins if name.endswith("_SHA")}
    if listed != wanted:
        die(f"sources.json lists downloads {sorted(listed)}, fetch-tools.sh pins {sorted(wanted)}")
    paths = {}
    for d in manifest["downloads"]:
        pin = d["pin"]
        if pins[f"{pin}_SHA"] != d["sha256"] or pins[f"{pin}_VER"] != d["version"]:
            die(f"{pin}: fetch-tools.sh now pins {pins[pin + '_VER']}, sources.json describes "
                f"{d['version']}. Take the inventory again for the new download.")
        path = cached_download(d["file"])
        if file_sha256(path) != d["sha256"]:
            die(f"{path} does not match the pin")
        paths[pin] = path
    return paths


def zip_files(path):
    """The zip's files, without its top folder."""
    with zipfile.ZipFile(path) as z:
        files = {}
        for info in z.infolist():
            if not info.is_dir():
                files[info.filename.split("/", 1)[1]] = z.read(info)
    return files


def upstream_binaries(manifest, downloads):
    """Zip path -> the bytes fetch-tools.sh takes it from."""
    found = {}

    def members(pin, strip, into, names=None):
        with zipfile.ZipFile(downloads[pin]) as z:
            for info in z.infolist():
                m = re.match(strip, info.filename)
                if m and not info.is_dir():
                    found[into + m[1]] = lambda p=downloads[pin], n=info.filename: zipfile.ZipFile(p).read(n)

    with zipfile.ZipFile(cached_download(ffmpeg_cache_name(manifest))) as z:
        for name in z.namelist():
            found["bin/ffmpeg/" + name] = lambda n=name: zipfile.ZipFile(
                cached_download(ffmpeg_cache_name(manifest))).read(n)
    members("VIPS", r"[^/]+/bin/(.+)", "bin/vips/")
    members("KID3", r"[^/]+/(.+)", "bin/kid3-cli/")
    members("EXIFTOOL", r"[^/]+/(exiftool_files/.+)", "bin/exiftool/")
    with zipfile.ZipFile(downloads["EXIFTOOL"]) as z:
        launcher = next(n for n in z.namelist() if n.endswith("/exiftool(-k).exe"))
    found["bin/exiftool/exiftool.exe"] = lambda: zipfile.ZipFile(downloads["EXIFTOOL"]).read(launcher)
    found["bin/czkawka/czkawka_cli.exe"] = downloads["CZKAWKA"].read_bytes
    libraw = fetch_tools_pins()["LIBRAW_VER"]
    built = cached_download(f"dcraw_emu-{libraw}-mingw64.exe")
    found["bin/dcraw_emu/dcraw_emu.exe"] = built.read_bytes
    return found


def check_binaries(manifest, files, downloads):
    """Every program and library in the zip is the pinned one and is listed, and
    none holds DVD or Blu-ray code."""
    for name, data in files.items():
        found = DISC_LIBRARIES.search(name.encode()) or (data[:2] == b"MZ" and DISC_LIBRARIES.search(data))
        if found:
            die(f"{name}: names a DVD or Blu-ray library ({found.group().decode()}), which we do not ship")
    upstream = upstream_binaries(manifest, downloads)
    binaries = sorted(n for n, data in files.items() if data[:2] == b"MZ" and n != "tidecomb.exe")
    patterns = [(p, c) for c in manifest["components"] for p in c.get("files", [])]
    for name in binaries:
        if not any(fnmatch.fnmatchcase(name, p) for p, _ in patterns):
            die(f"{name}: no component in sources.json accounts for it")
        if name not in upstream or upstream[name]() != files[name]:
            die(f"{name}: differs from the pinned download, so the list does not describe it")
    for pattern, c in patterns:
        if not any(fnmatch.fnmatchcase(n, pattern) for n in binaries):
            die(f"{c['name']}: {pattern} matches nothing in the zip")
    for c in manifest["components"]:
        if "evidence" in c:
            name, expression = c["evidence"]
            if not re.search(expression.encode(), files.get(name, b"")):
                die(f"{c['name']}: {name} no longer holds {expression!r}")
    return binaries


def claim(manifest, prefix):
    """key -> component, for the components' "lists" entries of one kind."""
    claimed = {}
    for c in manifest["components"]:
        for entry in c.get("lists", []):
            kind, _, key = entry.partition(":")
            if kind == prefix:
                claimed[key] = c
    return claimed


def compare(manifest, prefix, listed, where):
    """A builder's list against the components that claim its entries. A list
    entry's value of None means the builder gives no version for it."""
    claimed = claim(manifest, prefix)
    for key, version in listed.items():
        if key not in claimed:
            die(f"{where} lists {key}, and no component in sources.json claims it")
        if version is not None and claimed[key]["version"] != version:
            die(f"{where} has {key} {version}, sources.json has {claimed[key]['version']}")
    extra = sorted(set(claimed) - set(listed))
    if extra:
        die(f"sources.json claims entries {where} does not list: {', '.join(extra)}")


def check_builder_lists(manifest, files, downloads):
    with zipfile.ZipFile(downloads["VIPS"]) as z:
        vips = json.loads(z.read(next(n for n in z.namelist() if n.endswith("/versions.json"))))
    compare(manifest, "vips", vips, "libvips' versions.json")

    notes = files["bin/VERSIONS.txt"].decode()
    for d in manifest["downloads"]:
        if d["version"] not in notes:
            die(f"the zip's VERSIONS.txt does not name {d['pin']} {d['version']}")


def check_notice(manifest, files):
    notice = (HERE / "NOTICE.txt").read_text()
    if files.get("NOTICE.txt", b"").decode().replace("\r", "") != notice.replace("\r", ""):
        die("the zip's NOTICE.txt is not the checkout's; rebuild the zip (task windows:zip)")
    for d in manifest["downloads"]:
        if d["version"] not in notice:
            die(f"NOTICE.txt does not name {d['pin']} {d['version']}")


def check(zip_path):
    manifest = load_manifest()
    downloads = check_downloads(manifest)
    files = zip_files(zip_path)
    binaries = check_binaries(manifest, files, downloads)
    check_ffmpeg_build(manifest, files)
    check_builder_lists(manifest, files, downloads)
    check_notice(manifest, files)
    print(f"sources: {len(binaries)} binaries and {len(manifest['components'])} components accounted for")
    return manifest


# --- fetching ----------------------------------------------------------------

def safe(text):
    return re.sub(r"[^A-Za-z0-9.+_-]+", "_", text)


def fetch_url(source):
    name = source.get("name") or safe(source["url"].split("?")[0].rstrip("/").rsplit("/", 1)[-1])
    path = CACHE / "files" / f"{source['sha256'][:12]}-{name}"
    if path.is_file() and file_sha256(path) == source["sha256"]:
        return name, path
    path.parent.mkdir(parents=True, exist_ok=True)
    part = path.with_name(path.name + ".part")
    errors = []
    for url in filter(None, [source["url"], source.get("fallback_url")]):
        command = ["curl", "-fsSL", "--retry", "5", "--retry-all-errors", "--connect-timeout", "30",
                   "--speed-limit", "5000", "--speed-time", "60", "-o", str(part), url]
        if subprocess.run(command).returncode != 0:
            errors.append(f"{url}: download failed")
        elif file_sha256(part) != source["sha256"]:
            errors.append(f"{url}: does not match its SHA-256")
        else:
            part.replace(path)
            return name, path
    part.unlink(missing_ok=True)
    die("; ".join(errors))


def git(repo, *args, check=True):
    result = subprocess.run(["git", f"--git-dir={repo}", *args], capture_output=True)
    if check and result.returncode != 0:
        die(f"git {' '.join(args)}: {result.stderr.decode().strip()}")
    return result


def has_commit(repo, commit):
    return git(repo, "cat-file", "-e", f"{commit}^{{commit}}", check=False).returncode == 0


def fetch_git(label, url, commit, skip, out):
    """git archive of one commit and of its submodules, appended to out."""
    if not re.fullmatch(r"[0-9a-f]{40}", commit):
        die(f"{label}: {commit} is not a full commit hash")
    repo = CACHE / "git" / f"{safe(url)}.git"
    archive = CACHE / "files" / f"{safe(label)}-{commit[:12]}.tar.gz"
    listing = archive.with_name(archive.name + ".submodules")
    if not (archive.is_file() and listing.is_file()):
        if not repo.is_dir():
            subprocess.run(["git", "init", "-q", "--bare", str(repo)], check=True)
        if not has_commit(repo, commit):
            git(repo, "fetch", "-q", "--depth", "1", url, commit, check=False)
        if not has_commit(repo, commit):  # a server that will not serve a bare commit
            git(repo, "fetch", "-q", url, "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
        if not has_commit(repo, commit):
            die(f"{label}: {url} does not have commit {commit}")
        modules = []
        links = {}
        for entry in git(repo, "ls-tree", "-r", "-z", commit).stdout.split(b"\0"):
            if entry.startswith(b"160000 "):
                meta, path = entry.split(b"\t", 1)
                links[path.decode()] = meta.split()[2].decode()
        if links:
            config = git(repo, "config", "--blob", f"{commit}:.gitmodules", "--list").stdout.decode()
            values = dict(line.split("=", 1) for line in config.splitlines())
            for key, path in values.items():
                if key.endswith(".path") and path in links:
                    where = values[key[:-5] + ".url"]
                    if where.startswith("."):
                        where = posixpath.normpath(url.split("://", 1)[1] + "/" + where)
                        where = url.split("://", 1)[0] + "://" + where
                    modules.append([path, where, links.pop(path)])
        if links:
            die(f"{label}: submodules without a URL: {', '.join(links)}")
        tar = git(repo, "archive", "--format=tar", f"--prefix={safe(label)}/", commit).stdout
        archive.parent.mkdir(parents=True, exist_ok=True)
        part = archive.with_name(archive.name + ".part")
        part.write_bytes(subprocess.run(["gzip", "-n"], input=tar, capture_output=True, check=True).stdout)
        part.replace(archive)
        listing.write_text(json.dumps(modules))
    head = subprocess.run(["gzip", "-dc", str(archive)], capture_output=True, check=True).stdout[:4096]
    stated = subprocess.run(["git", "get-tar-commit-id"], input=head, capture_output=True)
    if stated.stdout.decode().strip() != commit:
        die(f"{archive} does not hold commit {commit}")
    out.append((archive.name, archive, f"{url} commit {commit}"))
    for path, where, sub in json.loads(listing.read_text()):
        if path not in skip:
            fetch_git(f"{label}+{path.replace('/', '_')}", where, sub, skip, out)


def fetch_crates(source, archive, out):
    """Every crates.io package of a lock file inside an archive already fetched."""
    import concurrent.futures
    import tomllib

    import czkawka_crates

    with tarfile.open(archive) as tar:
        member = next((m for m in tar if m.name.split("/", 1)[-1] == source["cargo_lock"]), None)
        if member is None:
            die(f"{archive.name} has no {source['cargo_lock']}")
        lock = tomllib.loads(tar.extractfile(member).read().decode())
    crates = []
    for p in lock["package"]:
        origin = p.get("source")
        if origin is None:  # part of the archive itself
            continue
        if not origin.startswith("registry+https://github.com/rust-lang/crates.io-index"):
            die(f"{p['name']} {p['version']}: not from crates.io ({origin}); list its source by hand")
        crates.append((p["name"], p["version"], p["checksum"]))
    directory = CACHE / "crates"
    directory.mkdir(parents=True, exist_ok=True)
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
        list(pool.map(lambda c: czkawka_crates.fetch_one(c, directory), crates))
    for name, version, _ in crates:
        file = f"{name}-{version}.crate"
        out.append((file, directory / file, f"https://static.crates.io/crates/{name}/{file}"))


def fetch(component):
    """[(file name, path, origin)] for one component's sources."""
    out = []
    for source in component.get("sources", []):
        if "url" in source:
            name, path = fetch_url(source)
            out.append((name, path, source["url"]))
        elif "git" in source:
            fetch_git(component["name"], source["git"], source["commit"],
                      source.get("skip_submodules", []), out)
        elif "cargo_lock" in source:
            if not out:
                die(f"{component['name']}: cargo_lock has no source before it")
            fetch_crates(source, out[-1][1], out)
        else:
            die(f"{component['name']}: unknown source {source}")
    return out


# --- checks that need the sources ---------------------------------------------

def recipe_values(archives):
    """(package, VERSION|CHECKSUM) as MXE would resolve it for this build: the
    base recipes, then each plugin folder in the order build.sh passes them."""
    order = ["src", "plugins/llvm-mingw", "build", "build/plugins/mozjpeg", "build/plugins/all-deps",
             "build/plugins/zlib-ng", "build/plugins/proxy-libintl"]
    texts = {}
    for archive in archives:
        with tarfile.open(archive) as tar:
            for member in tar:
                path = member.name.split("/", 1)[-1]
                folder, _, name = path.rpartition("/")
                if folder in order and name.endswith(".mk"):
                    texts[(order.index(folder), name)] = tar.extractfile(member).read().decode()
    values = {}
    for key in sorted(texts):
        package = None
        for line in texts[key].splitlines():
            m = re.match(r"PKG\s*:=\s*(\S+)", line)
            if m:
                package = m[1]
                continue
            m = re.match(r"(\$\(PKG\)|[\w.+-]+?)_(VERSION|CHECKSUM)\s*:=\s*(\S+)", line)
            if m:
                values[(package if m[1] == "$(PKG)" else m[1], m[2])] = m[3]
    return values


def check_recipes(manifest, fetched):
    archives = [path for c in manifest["components"] if c.get("role") == "mxe"
                for _, path, _ in fetched[(c["group"], c["name"])]]
    values = recipe_values(archives)
    for c in manifest["components"]:
        package = c.get("recipe")
        if not package:
            continue
        if values.get((package, "VERSION")) != c["version"]:
            die(f"{c['name']}: the MXE recipe builds {values.get((package, 'VERSION'))}, "
                f"sources.json has {c['version']}")
        pinned = c["sources"][0].get("sha256")
        if pinned and values.get((package, "CHECKSUM")) != pinned:
            die(f"{c['name']}: the pinned SHA-256 is not the MXE recipe's")


def check_kid3_script(manifest, fetched):
    """kid3's build.sh names the versions its Windows package is built from."""
    kid3 = next(c for c in manifest["components"] if c.get("role") == "kid3")
    script = None
    for _, path, _ in fetched[(kid3["group"], kid3["name"])]:
        with tarfile.open(path) as tar:
            for member in tar:
                if member.name.split("/", 1)[-1] == "build.sh":
                    script = tar.extractfile(member).read().decode()
    if script is None:
        die("kid3's source has no build.sh")
    listed = {}
    for name, value in re.findall(r"^\s*([a-z0-9]+)_version=(\d\S*)", script, re.M):
        if name not in manifest["kid3_not_in_windows_build"]:
            listed.setdefault(name, value)
    compare(manifest, "kid3", listed, "kid3's build.sh")


# --- packing -----------------------------------------------------------------

def describe(manifest, placed, version):
    lines = [
        f"Source for the third-party software in Tidecomb Server {version} for Windows", "",
        "One entry per component inside the bundled programs: what it is, the license it",
        "is under, and its files under sources/. Libraries under permissive licenses are",
        "included where they are part of a GPL program or library, as their source is",
        "part of that program's.", "",
        "Tidecomb's own source (AGPL-3.0-or-later) is the repository at this release:",
        "https://github.com/tidecomb/tidecomb-server",
        f"Release page: {RELEASES.format(version=version)}", "",
        "Version basis: 'builder' is the builder's own list; 'binary' is a string in the",
        "shipped file; 'inferred' is the package current at the build's date, because",
        "neither names one.", "",
    ]
    for group, title in manifest["groups"].items():
        lines += ["=" * 72, title, "=" * 72, ""]
        for c in (c for c in manifest["components"] if c["group"] == group):
            lines.append(f"{c['name']} {c['version']}  ({c['license']})  [{c.get('basis', 'builder')}]")
            for path, origin in placed[(c["group"], c["name"])][:4]:
                lines += [f"    {path}", f"      from {origin}"]
            more = len(placed[(c["group"], c["name"])]) - 4
            if more > 0:
                lines.append(f"    and {more} more files in the same folder")
            if c.get("source_not_needed"):
                lines.append(f"    no source here: {c['source_not_needed']}")
            if c.get("note"):
                lines.append(f"    note: {c['note']}")
            lines.append("")
    return "\n".join(lines)


def pack(zip_path, version, out):
    manifest = check(zip_path)
    fetched = {}
    for number, c in enumerate(manifest["components"], 1):
        print(f"[{number}/{len(manifest['components'])}] {c['group']}/{c['name']} {c['version']}", flush=True)
        fetched[(c["group"], c["name"])] = fetch(c)
    check_recipes(manifest, fetched)
    check_kid3_script(manifest, fetched)

    top = f"tidecomb-{version}-windows-sources"
    members, placed, taken = {}, {}, {}
    for c in manifest["components"]:
        key = (c["group"], c["name"])
        placed[key] = []
        for name, path, origin in fetched[key]:
            # A file two components share is stored once.
            where = taken.get(path)
            if where is None:
                folder = f"sources/{c['group']}/{safe(c['name'])}-{safe(c['version'])}"
                where = f"{folder}/{name}"
                if where in members:
                    die(f"two different files would be {where}")
                members[where] = path
                taken[path] = where
            placed[key].append((where, origin))
    for name in ("fetch-tools.sh", "build-zip.sh", "build-ffmpeg.sh", "ffmpeg/Dockerfile", "ffmpeg/build.sh",
                 "sources.py", "sources.json"):
        members[f"packaging/windows/{name}"] = HERE / name
    for name in ("ffmpeg.conf", "definition.py"):
        members[f"packaging/ffmpeg/{name}"] = ROOT / "packaging" / "ffmpeg" / name
    members["scripts/image-sources/czkawka_crates.py"] = ROOT / "scripts" / "image-sources" / "czkawka_crates.py"
    members["NOTICE.txt"] = HERE / "NOTICE.txt"
    index = describe(manifest, placed, version).encode()

    out = pathlib.Path(out)
    out.parent.mkdir(parents=True, exist_ok=True)
    part = out.with_name(out.name + ".part")
    # Level 1: nearly every member is compressed already.
    with tarfile.open(part, "w:gz", compresslevel=1) as tar:
        info = tarfile.TarInfo(f"{top}/SOURCES.txt")
        info.size, info.mode = len(index), 0o644
        tar.addfile(info, io.BytesIO(index))
        for name, path in sorted(members.items()):
            info = tarfile.TarInfo(f"{top}/{name}")
            info.size, info.mode = path.stat().st_size, 0o644
            with open(path, "rb") as f:
                tar.addfile(info, f)
    size = part.stat().st_size
    if size >= ASSET_LIMIT:
        die(f"{part} is {size} bytes, over GitHub's {ASSET_LIMIT} for one release asset")
    part.replace(out)
    print(f"sources: wrote {out} ({size} bytes, {size / 1024 ** 2:.0f} MiB, {len(members) + 1} files)")


def main(argv):
    if sys.version_info < (3, 12):
        die("needs Python 3.12 or newer (brew install python)")
    if len(argv) == 2 and argv[0] == "check":
        check(argv[1])
    elif len(argv) == 4 and argv[0] == "pack":
        pack(*argv[1:])
    elif argv == ["ffmpeg-cache-name"]:
        print(ffmpeg_cache_name(load_manifest()))
    elif len(argv) == 2 and argv[0] == "ffmpeg-inputs":
        ffmpeg_inputs(load_manifest(), argv[1])
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
