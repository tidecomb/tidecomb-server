#!/usr/bin/env python3
"""Runs the features that bundled helpers make possible, against a built app.

    functional_test.py <app> [--skip-model] [--skip-transcription] [--hide-homebrew] [--keep]

Starts the app's own server binary with the app's Helpers first on PATH (and
Homebrew absent), on a throwaway data directory and database, over media it
generates itself. It never touches an installed app's database.

What it exercises: scan, thumbnails, HEIC view and convert, rating and title
writes on MP4, MKV and M4A, transcription (including downloading the model, 148
MB, unless --skip-model), similar-media detection, an HEVC encode and an HEVC
smart cut. --keep leaves the generated media and the server's log for inspection. Not covered, and reported as NOT RUN: RAW (no RAW file can be
generated here).

--hide-homebrew runs the server (and so every helper it starts) inside a sandbox
that denies reading, mapping or executing anything under /opt/homebrew and
/usr/local, so a library or plugin that is found there on this Mac, and would be
missing on another, fails here. A run without it passes on a Mac that has
Homebrew whatever the bundle depends on. --skip-transcription leaves out the
transcription step (it is reported as NOT RUN); `task macos:test:isolated` uses
both flags.

Run it on the SIGNED app: a hardened runtime can refuse what an unsigned build
allows. The wrapper (menu bar) is not started: it uses the user's own data.
"""

import json
import os
import pathlib
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

PORT = 8099
BASE = f"http://127.0.0.1:{PORT}/api"
results = []


def record(name, ok, detail=""):
    results.append((name, ok, detail))
    print(f"  {'PASS' if ok else 'FAIL'} {name}" + (f"  [{detail}]" if detail and not ok else ""), flush=True)


def not_run(name, why):
    results.append((name, None, why))
    print(f"  NOT RUN {name}: {why}")


class Api:
    def call(self, method, path, body=None, raw=False, timeout=120):
        data = None if body is None else json.dumps(body).encode()
        request = urllib.request.Request(BASE + path, data=data, method=method,
                                         headers={"Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(request, timeout=timeout) as response:
                payload = response.read()
                return response.status, (payload if raw else (json.loads(payload) if payload else {}))
        except urllib.error.HTTPError as error:
            payload = error.read()
            try:
                return error.code, json.loads(payload)
            except ValueError:
                return error.code, payload.decode(errors="replace")[:300]

    def wait(self, path, finished, seconds=300, what=""):
        end = time.time() + seconds
        last = None
        while time.time() < end:
            status, last = self.call("GET", path)
            if status == 200 and finished(last):
                return last
            time.sleep(1)
        raise TimeoutError(f"{what or path}: still not finished after {seconds}s: {str(last)[:300]}")


def run(*command, env=None, timeout=300):
    return subprocess.run(command, capture_output=True, text=True, env=env, timeout=timeout)


def probe(env, path, entries, stream=None):
    command = ["ffprobe", "-v", "error", "-of", "json", "-show_entries", entries]
    if stream:
        command += ["-select_streams", stream]
    return json.loads(run(*command, str(path), env=env).stdout or "{}")


def main(argv):
    flags = ("--skip-model", "--skip-transcription", "--hide-homebrew", "--keep")
    skip_model, skip_transcription = "--skip-model" in argv, "--skip-transcription" in argv
    hide, keep = "--hide-homebrew" in argv, "--keep" in argv
    argv = [a for a in argv if a not in flags]
    if len(argv) != 1:
        sys.exit(__doc__)
    app = pathlib.Path(argv[0]).resolve() / "Contents"
    helpers, server = app / "Helpers", app / "MacOS" / "tidecomb-server"
    if not server.is_file():
        sys.exit(f"no app at {argv[0]}")
    root = pathlib.Path(tempfile.mkdtemp(prefix="functest-", dir=str(pathlib.Path(argv[0]).resolve().parent)))
    for name in ("home", "data", "media/video", "media/photo", "media/music", "out"):
        (root / name).mkdir(parents=True)
    # Homebrew is not on PATH: only the app's own tools can answer.
    env = {"PATH": f"{helpers}:/usr/bin:/bin", "HOME": str(root / "home")}
    api, process = Api(), None
    try:
        if hide:
            check_sandbox()
        process = start(server, env, root, hide)
        generate(env, root)
        scan(api, root)
        ids = lookup(api)
        thumbnails(api, ids)
        heic(api, env, ids, root)
        tags(api, env, ids, root)
        similar(api, ids)
        encode_and_cut(api, env, ids, root)
        if skip_transcription:
            not_run("transcription", "--skip-transcription")
        elif skip_model:
            not_run("transcription", "--skip-model")
        else:
            transcription(api, env, ids, root)
        not_run("RAW photo", "no RAW file can be generated here: test one by hand")
    except Exception as error:  # noqa: BLE001 - report, then clean up
        record("the test run itself", False, repr(error))
    finally:
        if process:
            process.send_signal(signal.SIGTERM)
            try:
                process.wait(20)
            except subprocess.TimeoutExpired:
                process.kill()
        problems = server_log_problems(root / "data")
        record("no helper failed to load or was killed (server log)", not problems, "; ".join(problems[:5]))
        if keep:
            print(f"kept: {root}")
        else:
            shutil.rmtree(root, ignore_errors=True)
    failed = [r for r in results if r[1] is False]
    skipped = [r for r in results if r[1] is None]
    print(f"\nfunctional_test: {sum(r[1] is True for r in results)} passed, {len(failed)} FAILED, "
          f"{len(skipped)} not run")
    sys.exit(1 if failed else 0)


# Reads, maps (a library loaded by dyld or dlopen) and executes under these two
# prefixes are refused. /usr/local is empty on a clean Mac; /opt/homebrew is absent.
HIDE_HOMEBREW = ('(version 1)(allow default)'
                 '(deny file-read* file-map-executable process-exec* '
                 '(subpath "/opt/homebrew") (subpath "/usr/local"))')


def check_sandbox():
    """The sandbox must really hide Homebrew: one that silently does nothing would
    make every pass below meaningless."""
    probe = pathlib.Path("/opt/homebrew")
    if not probe.exists():
        record("the sandbox hides Homebrew", True, "this Mac has no /opt/homebrew")
        return
    done = subprocess.run(["sandbox-exec", "-p", HIDE_HOMEBREW, "/bin/ls", str(probe)],
                          capture_output=True, text=True)
    record("the sandbox hides Homebrew", done.returncode != 0 and "not permitted" in done.stderr,
           (done.stdout + done.stderr)[:200])


def start(server, env, root, hide=False):
    log = open(root / "server.out", "w")
    command = [str(server), "serve", "--addr", f"127.0.0.1:{PORT}", "--data-dir", str(root / "data"),
               "--db-path", str(root / "data" / "test.db"), "--no-maintenance", "--announce=false"]
    if hide:
        command = ["sandbox-exec", "-p", HIDE_HOMEBREW, *command]
    process = subprocess.Popen(command, env=env, stdout=log, stderr=subprocess.STDOUT)
    for _ in range(40):
        try:
            urllib.request.urlopen(BASE + "/version", timeout=2)
            return process
        except OSError:
            time.sleep(0.5)
    raise RuntimeError("the server did not start")


def generate(env, root):
    """Media made with the app's own ffmpeg, which is itself part of the test."""
    media = root / "media"

    def ff(*args):
        done = run("ffmpeg", "-hide_banner", "-loglevel", "error", "-y", *args, env=env)
        if done.returncode != 0:
            raise RuntimeError("ffmpeg: " + done.stderr[-300:])

    h264 = ["-c:v", "libx264", "-g", "20", "-pix_fmt", "yuv420p", "-c:a", "aac"]
    src = ["-f", "lavfi", "-i", "testsrc=duration=8:size=320x240:rate=10", "-f", "lavfi", "-i", "sine=duration=8"]
    ff(*src, *h264, "-shortest", str(media / "video" / "clip.mp4"))
    ff(*src, *h264, "-shortest", str(media / "video" / "clip.mkv"))
    ff("-f", "lavfi", "-i", "testsrc=duration=12:size=320x240:rate=10", "-f", "lavfi", "-i", "sine=duration=12",
       "-c:v", "libx265", "-x265-params", "keyint=30:min-keyint=30:log-level=none", "-tag:v", "hvc1",
       "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", str(media / "video" / "hevc.mp4"))
    ff("-f", "lavfi", "-i", "sine=duration=5", "-c:a", "aac", str(media / "music" / "tone.m4a"))
    # Photos: p1 and p2 are one picture exported twice; p3 is a different one.
    ff("-f", "lavfi", "-i", "testsrc2=size=640x480", "-frames:v", "1", str(media / "photo" / "p1.jpg"))
    ff("-i", str(media / "photo" / "p1.jpg"), "-vf", "scale=600:450", "-q:v", "2", str(media / "photo" / "p2.jpg"))
    # czkawka ignores files under 16 KiB by default, which would hide a pair.
    for name in ("p1.jpg", "p2.jpg"):
        if (media / "photo" / name).stat().st_size < 17000:
            raise RuntimeError(f"{name} is too small for similar-media detection")
    ff("-f", "lavfi", "-i", "mandelbrot=size=640x480", "-ss", "3", "-frames:v", "1", str(media / "photo" / "p3.jpg"))
    ff("-f", "lavfi", "-i", "testsrc=size=640x480", "-frames:v", "1", str(root / "out" / "heic-source.png"))
    done = run("/usr/bin/sips", "-s", "format", "heic", str(root / "out" / "heic-source.png"),
               "--out", str(media / "photo" / "phone.heic"))
    if done.returncode != 0:
        raise RuntimeError("sips could not make a HEIC file: " + done.stderr[-200:])
    # Speech, for transcription: macOS's own voice.
    run("/usr/bin/say", "-o", str(root / "out" / "speech.aiff"),
        "Hello. This is a test of the Tidecomb media server. The quick brown fox jumps over the lazy dog.")
    ff("-f", "lavfi", "-i", "testsrc=duration=12:size=320x240:rate=10", "-i", str(root / "out" / "speech.aiff"),
       *h264, "-shortest", str(media / "video" / "speech.mp4"))


def scan(api, root):
    print("== scan")
    for name, kind in (("video", "video"), ("photo", "photo"), ("music", "audio")):
        status, body = api.call("POST", "/libraries",
                                {"id": name, "name": name, "path": str(root / "media" / name), "type": kind})
        record(f"library {name} created", status == 200, f"{status} {body}")
        status, body = api.call("POST", f"/libraries/{name}/scan")
        record(f"scan {name} starts", status == 202, f"{status} {body}")
        done = api.wait(f"/libraries/{name}/scan", lambda j: j.get("state") != "running", 120, f"scan {name}")
        found = done.get("result", {})
        expected = {"video": 4, "photo": 4, "music": 1}[name]
        record(f"scan {name} indexed {expected} files with metadata",
               found.get("found") == expected and found.get("meta_failed") == 0 and found.get("meta_updated") == expected,
               str(found))


def lookup(api):
    ids = {}
    for library in ("video", "photo", "music"):
        _, body = api.call("GET", f"/search?library={library}&limit=50")
        for item in body.get("results", []):
            ids[item["path"]] = item
    return ids


def thumbnails(api, ids):
    print("== thumbnails")
    for path in ("clip.mp4", "clip.mkv", "hevc.mp4", "p1.jpg", "phone.heic"):
        item = ids.get(path)
        if not item:
            record(f"thumbnail of {path}", False, "not indexed")
            continue
        status, data = api.call("GET", f"/files/{item['id']}/thumb", raw=True)
        record(f"thumbnail of {path}", status == 200 and isinstance(data, bytes) and len(data) > 500, f"{status}")


def heic(api, env, ids, root):
    print("== HEIC")
    item = ids.get("phone.heic")
    if not item:
        record("HEIC file indexed", False, "missing")
        return
    status, data = api.call("GET", f"/files/{item['id']}/view", raw=True, timeout=120)
    record("HEIC view returns a JPEG", status == 200 and data[:2] == b"\xff\xd8", f"{status}")
    if status == 200:
        (root / "out" / "view.jpg").write_bytes(data)
        size = run("/usr/bin/sips", "-g", "pixelWidth", str(root / "out" / "view.jpg")).stdout
        # The server renders the long edge at 2048 px, so a 640 px picture is enlarged.
        record("HEIC view decodes as a picture at least as wide as the source",
               size.strip().endswith(("640", "2048")) or "pixelWidth: 2048" in size, size.strip())
    status, body = api.call("POST", "/files/convert", {"selector": {"ids": [item["id"]]}, "format": "jpeg"})
    record("HEIC to JPEG convert starts", status == 202, f"{status} {body}")
    if status == 202:
        job = api.wait("/files/convert", lambda j: j.get("state") != "running", 180, "convert")
        converted = (root / "media" / "photo" / "phone.jpg").is_file() or (root / "media" / "photo" / "phone.jpeg").is_file()
        record("HEIC to JPEG convert wrote a JPEG", converted, str(job)[:300])
    other = ids.get("p3.jpg")
    status, body = api.call("POST", "/files/convert", {"selector": {"ids": [other["id"]]}, "format": "heic"})
    record("JPEG to HEIC convert starts", status == 202, f"{status} {body}")
    if status == 202:
        job = api.wait("/files/convert", lambda j: j.get("state") != "running", 180, "convert")
        record("JPEG to HEIC convert wrote a HEIC", (root / "media" / "photo" / "p3.heic").is_file(), str(job)[:300])


def tags(api, env, ids, root):
    print("== rating and title writes")
    for path, directory in (("clip.mp4", "video"), ("clip.mkv", "video"), ("tone.m4a", "music")):
        item = ids.get(path)
        if not item:
            record(f"tags on {path}", False, "not indexed")
            continue
        status, body = api.call("PATCH", f"/files/{item['id']}", {"title": "Signed Test", "rating": 4})
        ok = status == 200 and body.get("title") == "Signed Test" and body.get("rating") == 4
        record(f"title and rating written to {path}", ok, f"{status} {str(body)[:200]}")
        shown = probe(env, root / "media" / directory / path, "format_tags=title,TITLE")
        found = json.dumps(shown).lower()
        record(f"title is in {path} itself (read back with ffprobe)", "signed test" in found, found[:200])


def similar(api, ids):
    print("== similar media")
    status, body = api.call("POST", "/tools/similar", {"kind": "photo"})
    record("similarity run starts", status == 202, f"{status} {body}")
    if status != 202:
        return
    api.wait("/jobs", lambda j: not any(x.get("id", "").startswith("similar") for x in j.get("jobs", [])), 300, "similar")
    _, report = api.call("GET", "/tools/similar?kind=photo")
    groups = report.get("groups", [])
    members = [{m.get("path") for m in g.get("members", g.get("files", []))} for g in groups]
    together = any({"p1.jpg", "p2.jpg"} <= g for g in members)
    record("p1.jpg and p2.jpg are grouped as similar", together, str(report)[:300])
    record("the different picture is not in that group", not any("p3.jpg" in g and "p1.jpg" in g for g in members))


def encode_and_cut(api, env, ids, root):
    print("== HEVC encode and smart cut")
    _, listed = api.call("GET", "/encoding-profiles")
    profile = next((p for p in listed.get("profiles", []) if p["codec"] == "h265"), None)
    item = ids.get("clip.mp4")
    if not profile or not item:
        record("an H.265 profile and a source exist", False, str(listed)[:200])
        return
    status, body = api.call("POST", "/files/encode",
                            {"selector": {"ids": [item["id"]]}, "profile_id": profile["id"],
                             "save_as_new": True, "filename": "encoded"})
    record("HEVC encode starts", status == 202, f"{status} {body}")
    if status == 202:
        job = api.wait("/files/encode", lambda j: j.get("state") != "running", 300, "encode")
        target = root / "media" / "video" / "encoded.mp4"
        codec = probe(env, target, "stream=codec_name", "v:0") if target.is_file() else {}
        record("the encode wrote an HEVC video", codec.get("streams", [{}])[0].get("codec_name") == "hevc", str(job)[:300])
    source = ids.get("hevc.mp4")
    status, body = api.call("POST", f"/files/{source['id']}/cut",
                            {"start": 4.5, "end": 10.2, "smart": True, "profile_id": profile["id"],
                             "save_as_new": True})
    record("HEVC smart cut starts", status == 202, f"{status} {str(body)[:300]}")
    if status == 202:
        job = api.wait(f"/files/{source['id']}/cut", lambda j: j.get("state") != "running", 300, "cut")
        made = [p for p in (root / "media" / "video").glob("hevc*") if p.name != "hevc.mp4"]
        length = 0.0
        if made:
            shown = probe(env, made[0], "format=duration").get("format", {}).get("duration", "0")
            length = float(shown)
        record("the smart cut kept about 5.7 seconds", bool(made) and abs(length - 5.7) < 0.7,
               f"{[p.name for p in made]} {length} {str(job)[:300]}")


def transcription(api, env, ids, root):
    print("== transcription")
    status, body = api.call("PATCH", "/setup", {"downloads_enabled": True})
    record("downloads switched on in this throwaway server", status == 200, f"{status} {body}")
    status, body = api.call("POST", "/setup/whisper-base/install")
    record("model install starts", status in (200, 202), f"{status} {str(body)[:200]}")
    try:
        api.wait("/setup", lambda j: any(c["name"] == "whisper-base" and c.get("found") for c in j["components"]),
                 900, "model download")
    except TimeoutError as error:
        record("model downloaded", False, str(error))
        return
    record("model downloaded", True)
    item = ids.get("speech.mp4")
    status, body = api.call("POST", f"/files/{item['id']}/transcribe")
    record("transcription starts", status == 202, f"{status} {str(body)[:300]}")
    if status != 202:
        return
    job = api.wait(f"/files/{item['id']}/transcribe", lambda j: j.get("state") != "running", 900, "transcribe")
    done = run("ffmpeg", "-v", "error", "-i", str(root / "media" / "video" / "speech.mp4"), "-map", "0:s:0",
               "-f", "srt", "-", env=env)
    text = done.stdout.lower()
    record("the transcript is in the file and holds spoken words",
           done.returncode == 0 and ("fox" in text or "hello" in text or "tidecomb" in text),
           f"{done.stderr[-200:]} {text[:200]} {str(job)[:200]}")


def server_log_problems(data):
    log = data / "tidecomb.log"
    if not log.is_file():
        return ["no server log"]
    needles = ("library not loaded", "dyld", "killed", "code signature", "not permitted", "operation not permitted")
    return [line.strip()[:200] for line in log.read_text(errors="replace").splitlines()
            if any(n in line.lower() for n in needles)]


if __name__ == "__main__":
    main(sys.argv[1:])
