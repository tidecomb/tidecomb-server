#!/usr/bin/env node
// The dashboard smoke test (`task smoke:web`): drives the real page in headless browsers against throwaway servers.
//
//   scripts/smoke-web.mjs [chromium] [firefox]      default: each one that is installed, side by side
//
// Covers sign-in, playback, Volume Leveling, the settings lists, the Chapters tab's pictures and seeking, rotation while playing, and chapter and subtitle
// edits on real phone recordings, which must keep every track the phone wrote, the way up, and what was trimmed off hidden. On a Mac, AVFoundation (what QuickTime
// and the iPhone play with) is then asked about the edited files. Prints one line per failure and a count.
//
// Media is synthesized, except the phone recordings: they cannot be. They are in `apple/` in the folder TIDECOMB_FIXTURES
// names (the environment, or that one line of .env); without one, its checks are reported as skipped. The files are copied
// first, never changed. Needs Node 22+, ffmpeg, a built ./tidecomb, and a browser. BROWSER_BIN picks the Chromium one;
// use a build with H.264 (Brave, Chrome), which Playwright's Chromium lacks.
//
// SMOKE_IMAGE names a container image to serve from instead of ./tidecomb (`task smoke:web:image`): then every scan, edit
// and transcode uses the media tools that ship. Only making the test media and inspecting the results stays on this
// machine. Docker must be able to mount this repo's .data/smoke-web.

import {execFile, spawn} from 'node:child_process';
import {createHash} from 'node:crypto';
import {existsSync, readFileSync} from 'node:fs';
import {copyFile, mkdir, mkdtemp, readFile, rm, writeFile} from 'node:fs/promises';
import {createServer} from 'node:net';
import {delimiter, dirname, join} from 'node:path';
import {fileURLToPath} from 'node:url';
import {promisify} from 'node:util';

const repo = dirname(dirname(fileURLToPath(import.meta.url)));
const binary = join(repo, 'tidecomb'), image = process.env.SMOKE_IMAGE;
const out = join(repo, '.data/smoke-web');
const run = promisify(execFile);
/** The command that runs tidecomb with these arguments. In a container the files have the same paths and the same owner. */
const tidecomb = (args, options = []) => image
  ? ['docker', ['run', '--rm', '--user', `${process.getuid()}:${process.getgid()}`, '-v', `${out}:${out}`, ...options, image, ...args]]
  : [binary, args];
const sleep = ms => new Promise(r => setTimeout(r, ms));
const USER = 'tester', PASSWORD = 'orchid-lantern-42';
// The caller's settings (a token, a database path) must not reach the throwaway server.
const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !k.startsWith('TIDECOMB_')));

const onPath = names => names.flatMap(n => process.env.PATH.split(delimiter).map(d => join(d, n)));
const find = paths => paths.find(p => p && existsSync(p));
const browsers = {
  chromium: find([process.env.BROWSER_BIN, '/Applications/Brave Browser.app/Contents/MacOS/Brave Browser',
    '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
    ...onPath(['brave-browser', 'google-chrome', 'chromium', 'chromium-browser'])]),
  firefox: find([process.env.FIREFOX_BIN, '/Applications/Firefox.app/Contents/MacOS/firefox', ...onPath(['firefox'])]),
};

// By name: the first has every track the phone writes; the second is portrait (stored 1920x1080, turned 90 degrees) and
// trimmed on the phone, so an edit list hides its start.
const LANDSCAPE = 'iphone17pro-hevc10-dv8-apac.mov', PORTRAIT = 'iphone17pro-hevc10-dv8-apac-rot90-trimmed.mov';

function phoneRecording(name) {
  let dir = process.env.TIDECOMB_FIXTURES;
  if (!dir && existsSync(join(repo, '.env'))) {
    dir = readFileSync(join(repo, '.env'), 'utf8').match(/^TIDECOMB_FIXTURES=["']?([^"'\n]+)/m)?.[1];
  }
  const file = dir && join(dir, 'apple', name);
  return file && existsSync(file) ? file : undefined;
}

// ------------------------------------------------------------------ synthetic media

const CHAPTERS = 20, SECONDS = 3;
const colour = i => [[220, 40, 40], [40, 200, 40], [50, 50, 220], [220, 210, 40], [200, 50, 200]][i % 5];

/** A different colour per chapter after a black first second, so a row can be checked for the right picture. */
async function chaptered(path) {
  const frames = [];
  for (let i = 0; i < CHAPTERS; i++) for (let s = 0; s < SECONDS; s++) frames.push(Buffer.alloc(768, Buffer.from(s ? colour(i) : [0, 0, 0])));
  await writeFile(path + '.rgb', Buffer.concat(frames));
  await writeFile(path + '.txt', ';FFMETADATA1\n' + Array.from({length: CHAPTERS}, (_, i) =>
    `[CHAPTER]\nTIMEBASE=1/1\nSTART=${i * SECONDS}\nEND=${(i + 1) * SECONDS}\ntitle=Mark ${i + 1}\n`).join(''));
  await run('ffmpeg', ['-nostdin', '-v', 'error', '-y', '-f', 'rawvideo', '-pix_fmt', 'rgb24', '-s', '16x16', '-r', '1', '-i', path + '.rgb',
    '-f', 'lavfi', '-i', `sine=frequency=330:duration=${CHAPTERS * SECONDS}`, '-i', path + '.txt', '-map', '0:v', '-map', '1:a',
    '-map_metadata', '2', '-map_chapters', '2', '-r', '10', '-g', '10', '-vf', 'scale=640:360:flags=neighbor:out_color_matrix=bt709',
    '-colorspace', 'bt709', '-c:v', 'libx264', '-preset', 'veryfast', '-pix_fmt', 'yuv420p', '-c:a', 'aac', '-shortest', path]);
  await Promise.all([rm(path + '.rgb'), rm(path + '.txt')]);
}

const tracks = async path => JSON.parse((await run('ffprobe', ['-v', 'error', '-show_entries', 'stream=codec_type,codec_tag_string',
  '-of', 'json', path])).stdout).streams.map(s => `${s.codec_type}/${s.codec_tag_string}`);
const placeAndDate = async path => {
  const {tags = {}} = JSON.parse((await run('ffprobe', ['-v', 'error', '-show_entries', 'format_tags', '-of', 'json', path])).stdout).format;
  return ['location.ISO6709', 'creationdate'].map(k => tags[`com.apple.quicktime.${k}`]);
};
/** When each packet of the first `count` tracks is shown, and whether the edit list hides it (a D in its flags). */
const timeline = async (path, count) => (await run('ffprobe', ['-v', 'error', '-show_entries', 'packet=stream_index,pts_time,duration_time,flags',
  '-of', 'csv=p=0', path], {maxBuffer: 1 << 26})).stdout.trim().split('\n').filter(l => parseInt(l) < count).sort();
const shape = async path => {
  const {streams: [v], format} = JSON.parse((await run('ffprobe', ['-v', 'error', '-select_streams', 'v:0', '-show_entries',
    'stream=width,height:stream_side_data=rotation:format=duration', '-of', 'json', path])).stdout);
  return {stored: `${v.width}x${v.height}`, rotation: v.side_data_list?.find(d => 'rotation' in d)?.rotation, duration: +format.duration};
};

// Pictures are compared as small grey ones.
const GRID = [36, 64];
/** Every frame of a video turned 90 degrees, stood up by hand: what ffmpeg makes of the rotation is not relied on. */
async function greyFrames(path, ...input) {
  const {stdout} = await run('ffmpeg', ['-nostdin', '-v', 'error', '-noautorotate', ...input, '-i', path, '-map', '0:v:0', '-fps_mode', 'passthrough',
    '-vf', `transpose=clock,scale=${GRID.join(':')}:flags=area`, '-pix_fmt', 'gray', '-f', 'rawvideo', '-'], {encoding: 'buffer', maxBuffer: 1 << 26});
  const size = GRID[0] * GRID[1];
  return Array.from({length: stdout.length / size}, (_, i) => [...stdout.subarray(i * size, (i + 1) * size)]);
}
/** How alike two grey pictures are: 1 is the same, whatever the brightness and contrast. */
function alike(a, b) {
  const mean = x => x.reduce((n, v) => n + v, 0) / x.length, ma = mean(a), mb = mean(b);
  let ab = 0, aa = 0, bb = 0;
  a.forEach((v, i) => { ab += (v - ma) * (b[i] - mb); aa += (v - ma) ** 2; bb += (b[i] - mb) ** 2; });
  return ab / Math.sqrt(aa * bb) || 0;
}
const digest = async path => createHash('sha256').update(await readFile(path)).digest('hex');

// ------------------------------------------------------------------ browsers

const freePort = () => new Promise(r => {
  const s = createServer().listen(0, '127.0.0.1', () => { const {port} = s.address(); s.close(() => r(port)); });
});

async function until(what, fn, seconds = 20) {
  for (const end = Date.now() + seconds * 1000; ;) {
    const v = await Promise.resolve().then(fn).catch(() => null);
    if (v) return v;
    if (Date.now() > end) throw new Error(`timed out waiting for ${what}`);
    await sleep(200);
  }
}

async function socket(url) {
  const ws = new WebSocket(url);
  await new Promise((ok, bad) => { ws.onopen = ok; ws.onerror = () => bad(new Error('no socket')); });
  let seq = 0;
  const waiting = new Map();
  ws.onmessage = e => { const m = JSON.parse(e.data); waiting.get(m.id)?.(m); waiting.delete(m.id); };
  return (method, params = {}) => new Promise((ok, bad) => {
    const id = ++seq;
    waiting.set(id, m => m.error ? bad(new Error(`${method}: ${m.error.message ?? m.message}`)) : ok(m.result));
    ws.send(JSON.stringify({id, method, params}));
  });
}

/** `{go(url), eval(fn, ...args)}` over the DevTools protocol, or WebDriver BiDi for Firefox. */
async function open(kind, work, children) {
  const profile = join(work, 'profile');
  await mkdir(profile);
  const call = (fn, args) => `Promise.resolve((${fn})(...${JSON.stringify(args)})).then(v => JSON.stringify(v ?? null))`;
  if (kind === 'chromium') {
    children.push(spawn(browsers.chromium, ['--headless=new', '--remote-debugging-port=0', `--user-data-dir=${profile}`, '--no-first-run',
      '--mute-audio', '--autoplay-policy=no-user-gesture-required', '--window-size=1400,1000', 'about:blank'], {stdio: 'ignore'}));
    const port = await until('the browser', async () => (await readFile(join(profile, 'DevToolsActivePort'), 'utf8')).split('\n')[0]);
    const page = await until('a tab', async () => (await (await fetch(`http://127.0.0.1:${port}/json`)).json()).find(t => t.type === 'page'));
    const send = await socket(page.webSocketDebuggerUrl);
    await send('Page.enable');
    return {
      go: url => send('Page.navigate', {url}),
      async eval(fn, ...args) {
        const r = await send('Runtime.evaluate', {expression: call(fn, args), awaitPromise: true, userGesture: true});
        if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description?.split('\n')[0] ?? 'page script failed');
        return JSON.parse(r.result.value);
      },
      shot: async path => writeFile(path, Buffer.from((await send('Page.captureScreenshot')).data, 'base64')),
      // Asked to, because a snap's launcher does not pass a signal on and the browser would stay.
      close: () => Promise.race([send('Browser.close'), sleep(3000)]),
    };
  }
  await writeFile(join(profile, 'user.js'), ['media.autoplay.default", 0', 'media.volume_scale", "0.0"', 'browser.shell.checkDefaultBrowser", false',
    'datareporting.policy.dataSubmissionEnabled", false', 'app.update.auto", false'].map(p => `user_pref("${p});`).join('\n'));
  const port = await freePort();
  children.push(spawn(browsers.firefox, ['--headless', '--no-remote', '--profile', profile, '--remote-debugging-port', `${port}`,
    '--width', '1400', '--height', '1000', 'about:blank'], {stdio: 'ignore'}));
  const send = await until('Firefox', () => socket(`ws://127.0.0.1:${port}/session`), 40);
  await send('session.new', {capabilities: {}});
  const {context} = (await send('browsingContext.getTree')).contexts[0];
  return {
    go: url => send('browsingContext.navigate', {context, url, wait: 'none'}),
    async eval(fn, ...args) {
      const r = await send('script.evaluate', {expression: call(fn, args), target: {context}, awaitPromise: true, userActivation: true});
      if (r.type === 'exception') throw new Error(r.exceptionDetails.text);
      return JSON.parse(r.result.value);
    },
    shot: async path => writeFile(path, Buffer.from((await send('browsingContext.captureScreenshot', {context})).data, 'base64')),
  };
}

// ------------------------------------------------------------------ the walk

async function walk(kind) {
  const work = await mkdtemp(join(out, `${kind}-`));
  const children = [], failures = [];
  let passed = 0, skipped = 0, page, container;
  const skip = what => { skipped++; console.log(`skip  ${kind}: ${what}`); };
  const check = async (what, ok, detail = '') => {
    if (ok) { passed++; return; }
    failures.push(what);
    console.log(`  ${kind}: ${what} ${detail}`);
    await page?.shot(join(out, `FAIL-${kind}-${what.replace(/\W+/g, '-').slice(0, 50)}.png`)).catch(() => {});
  };
  const step = async (what, fn) => { try { await fn(); } catch (e) { await check(what, false, e.message); } };

  try {
    const media = join(work, 'videos');
    await mkdir(media);
    const film = join(media, 'chaptered.mp4'), phone = join(media, 'phone.mov'), recording = phoneRecording(LANDSCAPE);
    const upright = join(media, 'portrait.mov'), portrait = phoneRecording(PORTRAIT);
    await chaptered(film);
    if (recording) await copyFile(recording, phone);
    if (portrait) await copyFile(portrait, upright);

    // Two songs: one loud enough to be left alone, one to be raised.
    const music = join(work, 'music');
    await mkdir(music);
    for (const [name, level] of [['loud', 0.8], ['quiet', 0.1]]) {
      await run('ffmpeg', ['-nostdin', '-v', 'error', '-y', '-f', 'lavfi', '-i', `aevalsrc=${level}*sin(2*PI*1000*t)|${level}*sin(2*PI*1000*t):d=60`,
        join(music, `${name}.flac`)]);
    }

    const db = join(work, 'tc.db'), port = await freePort(), base = `http://127.0.0.1:${port}`;
    await run(...tidecomb(['library', 'add', '--db-path', db, '--id', 'videos', '--name', 'Videos', '--type', 'video', '--path', media]), {env});
    await run(...tidecomb(['library', 'add', '--db-path', db, '--id', 'music', '--name', 'Music', '--type', 'audio', '--path', music]), {env});
    await run(...tidecomb(['scan', '--db-path', db]), {env});
    container = `tidecomb-smoke-${kind}-${process.pid}`;
    children.push(spawn(...tidecomb(['serve', '--db-path', db, '--data-dir', join(work, 'data'), '--addr', image ? '0.0.0.0:8080' : `127.0.0.1:${port}`,
      '--announce=false', '--no-maintenance', '--log-file', join(out, `${kind}-server.log`)],
      ['--name', container, '-p', `127.0.0.1:${port}:8080`, '-e', 'TIDECOMB_ADMIN_USER', '-e', 'TIDECOMB_ADMIN_PASSWORD']),
      {env: {...env, TIDECOMB_ADMIN_USER: USER, TIDECOMB_ADMIN_PASSWORD: PASSWORD}, stdio: 'ignore'}));
    await until('the server', () => fetch(`${base}/api/version`).then(r => r.ok));

    let cookie = '';
    const api = async (method, path, body) => {
      const r = await fetch(`${base}/api/${path}`, {method, headers: {'Content-Type': 'application/json', Cookie: cookie},
        body: body && JSON.stringify(body)});
      if (!r.ok) throw new Error(`${method} ${path}: ${r.status} ${(await r.text()).slice(0, 200)}`);
      if (path === 'login') cookie = r.headers.getSetCookie()[0].split(';')[0];
      return r.json();
    };
    await api('POST', 'login', {username: USER, password: PASSWORD});
    const files = (await api('GET', 'search?limit=50')).results;
    const id = path => files.find(f => path.endsWith(f.path.split('/').pop())).id;

    page = await open(kind, work, children);
    const show = async path => {  // through about:blank, so a hash-only change still loads afresh
      await page.go('about:blank');
      await sleep(300);
      await page.go(`${base}/#/file/${id(path)}`);
      await until('the video', () => page.eval(() => document.querySelector('video')?.readyState >= 1));
    };
    const click = (selector, text) => page.eval((selector, text) => {
      const el = [...document.querySelectorAll(selector)].filter(e => e.textContent.trim().startsWith(text)).pop();
      if (!el) throw new Error(`nothing to click reads "${text}"`);
      el.click();
    }, selector, text);
    const video = () => page.eval(() => {
      const v = document.querySelector('video');
      return {t: v.currentTime, w: v.videoWidth, h: v.videoHeight, paused: v.paused, error: v.error?.message};
    });
    const plays = async () => {
      await page.eval(() => { const v = document.querySelector('video'); v.muted = true; return v.play(); });
      const from = (await video()).t;
      return until('playback to move on', async () => (await video()).t > from + 0.7, 15);
    };

    /** Sound alone moves the time on, so playing is not enough. The wait is for the server's transcode, if it is needed. */
    const picture = () => until('a picture', async () => (await video()).w > 0, 15).catch(() => false);

    await step('sign in', async () => {
      await page.go(base);
      await until('the sign-in form', () => page.eval(() => !!document.querySelector('input[type=password]')));
      await page.eval((user, password) => {
        const fill = (el, value) => {
          Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(el, value);
          el.dispatchEvent(new Event('input', {bubbles: true}));
        };
        const pass = document.querySelector('input[type=password]');
        fill([...document.querySelectorAll('input')].find(i => i !== pass && i.type !== 'checkbox'), user);
        fill(pass, password);
        pass.form.requestSubmit();
      }, USER, PASSWORD);
      await until('the dashboard', () => page.eval(() => !document.querySelector('input[type=password]') && document.body.innerText.includes('Videos')));
      passed++;
    });

    await step('a video plays', async () => { await show(film); await plays(); passed++; });

    await step('volume leveling', async () => {
      const [loud, quiet] = [id('loud.flac'), id('quiet.flac')];
      const coll = await api('POST', 'collections', {name: 'Songs', type: 'audio', ordered: true});
      await check('leveling is on for a new audio collection', coll.volume_leveling === true && coll.volume_leveling_level === 'normal');
      await api('POST', `collections/${coll.id}/items`, {file_ids: [loud, quiet]});
      const l = files.find(f => f.id === quiet).loudness;
      const boost = Math.min(-9 - l.integrated_lufs, -1 - l.true_peak_dbtp, 12);
      /** Plays a song from the collection; returns its level in dB, or null when it does not go through Web Audio. */
      const song = async (file, i) => {
        await page.go('about:blank');
        await sleep(300);
        await page.go(`${base}/#/collections/${coll.id}/file/${file}?i=${i}`);
        await until('the song', () => page.eval(() => document.querySelector('audio')?.readyState >= 1));
        await page.eval(() => {  // listen in on whatever reaches the speakers
          const connect = AudioNode.prototype.connect;
          AudioNode.prototype.connect = function (to, ...rest) {
            if (to === this.context.destination) {
              window.tap = this.context.createAnalyser();
              connect.call(this, window.tap);
            }
            return connect.call(this, to, ...rest);
          };
          return document.querySelector('audio').play();
        });
        await until('playback', () => page.eval(() => document.querySelector('audio').currentTime > 1));
      };
      const level = () => page.eval(() => {
        if (!window.tap) return null;
        const d = new Float32Array(window.tap.fftSize);
        window.tap.getFloatTimeDomainData(d);
        return 20 * Math.log10(Math.sqrt(2 * d.reduce((n, v) => n + v * v, 0) / d.length));  // a sine's peak
      });
      const near = (a, b) => a !== null && Math.abs(a - b) < 0.5;
      const plain = 20 * Math.log10(0.1);
      await song(loud, 0);
      await check('a loud song does not go through Web Audio', await level() === null);
      await song(quiet, 1);
      let now = await level();
      await check('a quiet song is raised', boost > 3 && near(now, plain + boost), `${now} dB, wanted ${plain + boost}`);
      await page.eval(id => { location.hash = `#/settings/collections/${id}`; }, coll.id);
      const at = await page.eval(() => document.querySelector('audio').currentTime);
      await until('the song to play on after its page is left', () => page.eval(at =>
        document.querySelector('.popup-player audio')?.currentTime > at + 0.5, at), 10);
      /** Picks a level in the collection's settings, saves it, and returns what the server then holds. */
      const choose = async value => {
        await until('the choice', () => page.eval(value => {
          const el = document.querySelector('select[id$="-leveling"]');
          Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value').set.call(el, value);
          el.dispatchEvent(new Event('change', {bubbles: true}));
          return el.value === value;
        }, value));
        await until('Save', () => click('.save-bar button', 'Save').then(() => true));
        await until('the save', () => page.eval(() => !document.querySelector('.save-bar')));
        return (await api('GET', `collections/${coll.id}`)).volume_leveling_level;
      };
      await check('the choices are Off, Normal and Stronger', await until('the choice', () => page.eval(() =>
        [...document.querySelector('select[id$="-leveling"]').options].map(o => o.value).join())) === 'off,normal,stronger');
      for (const [value, wanted, what] of [
        ['off', plain, 'off mid-song: back to its own level, still playing'],
        ['stronger', plain + boost, 'stronger: raised exactly as normal'],
        ['normal', plain + boost, 'normal: raised'],
      ]) {
        const saved = await choose(value);
        await until('the change', async () => near(await level(), wanted), 10).catch(() => {});
        now = await level();
        await check(what, saved === value && near(now, wanted) &&
          await page.eval(() => !document.querySelector('audio').paused), `${saved}, ${now} dB, wanted ${wanted}`);
      }
    });

    /** The first rows' pictures as [r,g,b], or null where one has not arrived. */
    const pictures = () => page.eval(() => [...document.querySelectorAll('ol.chapters li')].slice(0, 5).map(li => {
      const img = li.querySelector('img');
      if (!img?.complete || !img.naturalWidth) return null;
      const c = document.createElement('canvas');
      c.width = c.height = 1;
      const g = c.getContext('2d');
      g.drawImage(img, img.naturalWidth / 2, img.naturalHeight / 2, 1, 1, 0, 0, 1, 1);
      return [...g.getImageData(0, 0, 1, 1).data].slice(0, 3);
    }));
    const close = (a, b) => a && a.every((v, i) => Math.abs(v - b[i]) < 50);
    const showChapters = async () => {
      await show(film);
      await until('the Chapters tab', () => click('button', 'Chapters (').then(() => true));
    };

    await step('chapter pictures', async () => {
      await showChapters();
      const right = async () => (await pictures()).every((p, i) => close(p, colour(i)));
      await until('pictures', right, 30).catch(() => {});
      await check('each chapter shows its own picture', await right(), JSON.stringify(await pictures()));
      await page.eval(() => document.querySelectorAll('ol.chapters li')[3].click());
      await until('the seek', async () => Math.abs((await video()).t - 3 * 3) < 2);
      passed++;
      await api('PATCH', 'libraries/videos', {chapter_thumbnails: false});
      await showChapters();
      await check('setting off: text only', await page.eval(() =>
        document.querySelectorAll('ol.chapters li').length === 20 && !document.querySelector('ol.chapters .ch-thumb')));
      await api('PATCH', 'libraries/videos', {chapter_thumbnails: true, chapter_thumbnail_offset: 0});
      await showChapters();
      const black = async () => (await pictures()).every(p => close(p, [0, 0, 0]));
      await until('pictures', black, 30).catch(() => {});
      await check('offset 0: the first frame', await black(), JSON.stringify(await pictures()));
    });

    await step('rotation', async () => {
      const original = await digest(film);
      await show(film);
      await plays();
      await page.eval(() => { document.querySelector('video').currentTime = 20; });
      await sleep(500);
      await click('button', 'Edit');
      await sleep(300);
      await click('[role=menu] *, [class*=menu] button', 'Rotate right');
      await until('the picture to turn', async () => { const v = await video(); return v.w === 360 && v.h === 640; });
      const at = (await video()).t;
      await check('rotated while playing: carries on from the same place', at >= 19 && at < 35, `at ${at}`);
      await check('rotated while playing: still playing', await plays().catch(() => false));
      for (let i = 0; i < 3; i++) await api('POST', `files/${id(film)}/transform`, {rotate: 90});
      await check('four turns give back the same file', await digest(film) === original);
      await api('POST', `files/${id(film)}/transform`, {rotate: 90});  // left turned, for AVFoundation
    });

    if (!recording) skip(`phone recording (no apple/${LANDSCAPE} in TIDECOMB_FIXTURES)`);
    else await step('phone recording', async () => {
      const file = id(phone), before = await tracks(phone), origin = await placeAndDate(phone);
      const kept = now => before.every((t, i) => now[i] === t);
      await api('PUT', `files/${file}/chapters`, {chapters: [{start: 0, title: 'One'}, {start: 2, title: 'Two'}]});
      let now = await tracks(phone);
      await check('chapters keep every track the phone wrote', kept(now) && now.length > before.length, `${before} became ${now}`);
      await api('POST', `files/${file}/subtitles`, {language: 'eng', cues: [{start: 0.5, end: 3, text: 'A subtitle'}]});
      now = await tracks(phone);
      await check('subtitles keep every track the phone wrote', kept(now) && now.length > before.length + 1, `${before} became ${now}`);
      const record = await api('GET', `files/${file}`), was = files.find(f => f.id === file);
      await check('the place is still listed', was.gps_lat && record.gps_lat === was.gps_lat && record.gps_lon === was.gps_lon,
        JSON.stringify([record.gps_lat, record.gps_lon]));
      const kin = await placeAndDate(phone);
      await check('the place and date are kept', origin.every((v, i) => v && v === kin[i]), `${origin} became ${kin}`);
      await show(phone);
      await check('the dashboard plays it', await plays().catch(() => false), JSON.stringify(await video()));
      await check('the dashboard shows its picture', await picture(), JSON.stringify(await video()));
      await check('the dashboard lists its chapters', await page.eval(() => document.body.innerText.includes('Chapters (2)')));
      await copyFile(phone, join(work, 'edited.mov'));
      await api('PUT', `files/${file}/chapters`, {chapters: []});
      await api('DELETE', `files/${file}/subtitles?track=0`);
      now = await tracks(phone);
      await check('clearing both gives the first track list', now.join() === before.join(), `${before} became ${now}`);
    });

    if (!portrait) skip(`portrait, trimmed recording (no apple/${PORTRAIT} in TIDECOMB_FIXTURES)`);
    else await step('portrait recording', async () => {
      const file = id(upright), before = await tracks(upright), was = await shape(upright), times = await timeline(upright, before.length);
      const shown = await greyFrames(upright), all = await greyFrames(upright, '-ignore_editlist', '1');
      // The cut falls inside a frame: it is on screen from 10 ms before the clip's start to 23 ms after, so a player rightly
      // opens with it, while ffmpeg drops it. Hidden are the ones before it, which end before the cut.
      const start = all.findIndex(f => f.join() === shown[0].join()) - 1;
      const hidden = all.slice(0, Math.max(start, 0)), opening = all.slice(Math.max(start, 0), start + 4);
      // Without these the checks below could pass on any clip.
      await check('portrait: the clip is turned and has a hidden start', was.stored === '1920x1080' && Math.abs(was.rotation) === 90 &&
        hidden.length > 0 && times.some(l => l.includes('D')), JSON.stringify({...was, hidden: hidden.length}));

      /** The thumbnail (an address) or else the player's picture, as the page draws it. */
      const grey = src => page.eval(async (src, [w, h]) => {
        let el = document.querySelector('video');
        if (src) { el = new Image(); el.src = src; await el.decode(); }
        const c = document.createElement('canvas');
        [c.width, c.height] = [w, h];
        const g = c.getContext('2d');
        g.imageSmoothingQuality = 'high';
        g.drawImage(el, 0, 0, w, h);
        const d = g.getImageData(0, 0, w, h).data;
        return {w: el.naturalWidth ?? el.videoWidth, h: el.naturalHeight ?? el.videoHeight,
          px: Array.from({length: w * h}, (_, i) => 0.299 * d[4 * i] + 0.587 * d[4 * i + 1] + 0.114 * d[4 * i + 2])};
      }, src, GRID);
      const best = (frames, px) => Math.max(...frames.map(f => alike(f, px)));
      /** Checks a picture of the clip's first moment: the right way up, and not from what was trimmed off. */
      const first = async (what, {w, h, px}) => {
        const [up, down, cut] = [best(opening, px), best(opening.map(f => [...f].reverse()), px), best(hidden, px)];
        const detail = `${w}x${h}, alike: upright ${up.toFixed(3)}, upside down ${down.toFixed(3)}, hidden ${cut.toFixed(3)}`;
        await check(`${what} is upright`, w * 16 === h * 9 && up > 0.8 && up > down + 0.3, detail);
        await check(`${what} is not from the hidden start`, up > cut, detail);
      };
      const look = async when => {
        await show(upright);
        await first(`portrait, ${when}: the thumbnail`, await grey(await page.eval(() => document.querySelector('video').poster)));
        // A browser that cannot decode it gets the server's transcode, which swaps the player's source: play once that is in.
        await page.eval(() => { const v = document.querySelector('video'); v.muted = true; v.play().catch(() => {}); });
        await picture();
        await check(`portrait, ${when}: the dashboard plays it`, await plays().catch(() => false), JSON.stringify(await video()));
        const v = await video();
        await check(`portrait, ${when}: it shows as 1080x1920`, v.w === 1080 && v.h === 1920, JSON.stringify(v));
        await page.eval(() => new Promise((ok, bad) => {
          const el = document.querySelector('video');
          el.pause();
          el.addEventListener('seeked', () => setTimeout(ok, 300), {once: true});
          setTimeout(() => bad(new Error('no seek to the start')), 10000);
          el.currentTime = 0;
        }));
        await first(`portrait, ${when}: the player's first picture`, await grey());
        const long = await page.eval(() => document.querySelector('video').duration);
        await check(`portrait, ${when}: the player's duration`, Math.abs(long - was.duration) < 0.15, `${long}, the file says ${was.duration}`);
      };
      await look('as recorded');

      await api('PUT', `files/${file}/chapters`, {chapters: [{start: 0, title: 'One'}, {start: 1.5, title: 'Two'}]});
      const now = await tracks(upright), is = await shape(upright);
      await check('portrait: chapters keep every track', before.every((t, i) => now[i] === t) && now.length > before.length, `${before} became ${now}`);
      await check('portrait: chapters keep the rotation', is.stored === was.stored && is.rotation === was.rotation, JSON.stringify(is));
      await check('portrait: chapters keep the duration', Math.abs(is.duration - was.duration) < 0.01, `${was.duration} became ${is.duration}`);
      await check('portrait: chapters keep the trim', (await timeline(upright, before.length)).join() === times.join());
      await look('with chapters');
      await check('portrait: the dashboard lists its chapters', await page.eval(() => document.body.innerText.includes('Chapters (2)')));
    });

    // Last of the browser steps: it leaves the page signed in as someone else.
    await step('settings lists', async () => {
      const row = (name, fn) => page.eval(`(name, fn) => {
        const tr = [...document.querySelectorAll('table.libraries tbody tr')].find(r => r.querySelector('td > a')?.textContent === name);
        return tr ? (${fn})(tr) : null;
      }`, name);
      const names = () => page.eval(() => [...document.querySelectorAll('table.coll-tree td > a:not(.icon-btn)')].map(a => a.textContent));
      const list = async (hash, name) => {
        await page.go('about:blank');
        await sleep(300);
        await page.go(`${base}/#/settings/${hash}`);
        await until('the list', () => row(name, 'tr => true'));
      };
      const icon = "tr => { const a = tr.querySelector('.settings-link'); return [a.getAttribute('href'), a.getAttribute('aria-label')]; }";
      const [one, two] = [await api('POST', 'collections', {name: 'Alpha', type: 'video'}), await api('POST', 'collections', {name: 'Beta', type: 'video'})];

      await list('libraries', 'Videos');
      await check("a library's pencil opens its settings", (await row('Videos', icon)).join() === '#/libraries/videos,Edit settings: Videos');
      await row('Videos', "tr => { tr.querySelector('td > a').click(); return true; }");
      await until("the library, from its name", () => page.eval(() => location.hash.includes('library=videos')));

      await list('collections', 'Alpha');
      await check("a collection's pencil opens its settings", (await row('Alpha', icon)).join() === `#/settings/collections/${one.id},Edit settings: Alpha`);
      await row('Alpha', "tr => { tr.querySelector('input[type=checkbox]').click(); return true; }");
      const before = (await names()).indexOf('Alpha');
      await click('.coll-tools button', 'Move down');
      await until('the ticked row to move down', async () => (await names()).indexOf('Alpha') === before + 1);
      await click('.coll-tools button', 'Move up');
      await until('it to move back up', async () => (await names()).indexOf('Alpha') === before);
      const hidden = () => row('Alpha', "tr => tr.classList.contains('coll-hidden') && !!tr.querySelector('.coll-eye line')");
      const eye = "tr => { tr.querySelector('.coll-eye').click(); return true; }";
      await row('Alpha', eye);
      await until('the eye to hide it', hidden);
      await row('Alpha', eye);
      await until('the eye to show it', async () => !(await hidden()));
      await row('Alpha', "tr => { tr.querySelector('td > a').click(); return true; }");
      await until('the collection, from its name', () => page.eval(id => location.hash === `#/collections/${id}`, one.id));
      await until('its pencil', () => page.eval(() => { document.querySelector('.content .settings-link').click(); return true; }));
      await until('its settings', () => page.eval(() => !!document.querySelector('.collection-detail .settings-form')));

      const reader = await api('POST', 'users', {username: 'reader', password: PASSWORD});
      await api('PUT', `collections/${two.id}/shares/${reader.id}`, {role: 'viewer'});
      await page.eval(async password => {
        const r = await fetch('/api/login', {method: 'POST', headers: {'Content-Type': 'application/json'},
          body: JSON.stringify({username: 'reader', password})});
        if (!r.ok) throw new Error(`reader sign-in: ${r.status}`);
      }, PASSWORD);
      await list('collections', 'Beta');
      await check('a reader gets an info icon', (await row('Beta', icon))[1] === 'Details: Beta');
      await row('Beta', "tr => { tr.querySelector('.settings-link').click(); return true; }");
      await until('the details', () => page.eval(() => !!document.querySelector('.collection-detail')));
      await check('a reader sees no form', await page.eval(() => !document.querySelector('.settings-form')));
    });

    // What QuickTime Player and the iPhone play with. Once is enough: the files are the same for both browsers.
    if (process.platform === 'darwin' && kind === kinds[0]) await step('AVFoundation', async () => {
      const ask = async path => JSON.parse((await run('swift', [join(repo, 'scripts/smoke-avfoundation.swift'), path])).stdout);
      const [turned, edited] = await Promise.all([ask(film), recording && ask(join(work, 'edited.mov'))]);
      await check('AVFoundation shows the rotated video upright', turned.playable && turned.width === 360 && turned.height === 640, JSON.stringify(turned));
      if (edited) {
        await check('AVFoundation plays the edited phone video', edited.playable && edited.width > 0, JSON.stringify(edited));
        await check('AVFoundation lists its chapters', edited.chapters.join() === 'One,Two', JSON.stringify(edited));
        await check('AVFoundation lists its subtitles', edited.subtitles === 1, JSON.stringify(edited));
      }
    });
  } catch (e) {
    await check('set up', false, e.message);
  } finally {
    await page?.close?.().catch(() => {});
    await Promise.all(children.map(c => new Promise(done => {
      if (c.exitCode !== null || c.signalCode !== null) return done();
      c.once('exit', done);
      c.kill();
      setTimeout(() => c.kill('SIGKILL'), 5000).unref();
    })));
    // Already gone, unless its docker client had to be killed.
    if (image && container) await run('docker', ['rm', '-f', container]).catch(() => {});
    await rm(work, {recursive: true, force: true, maxRetries: 5});
  }
  console.log(`${failures.length ? 'FAIL' : 'ok  '}  ${kind}: ${passed} checks passed, ${failures.length} failed${skipped ? `, ${skipped} skipped` : ''}`);
  return !failures.length;
}

const asked = process.argv.slice(2);
const kinds = asked.length ? asked : Object.keys(browsers).filter(k => browsers[k]);
for (const k of kinds) if (!browsers[k]) { console.error(`smoke: no ${k} browser found`); process.exit(1); }
if (!kinds.length) { console.error('smoke: no browser found (BROWSER_BIN, FIREFOX_BIN)'); process.exit(1); }
if (!image && !existsSync(binary)) { console.error('smoke: no ./tidecomb (task build)'); process.exit(1); }
await rm(out, {recursive: true, force: true});
await mkdir(out, {recursive: true});
console.log(`smoke: ${kinds.join(' and ')}, served by ${image ? `the image ${image}` : 'the local build and this machine\'s media tools'}`);
const results = await Promise.all(kinds.map(walk));
console.log(results.every(Boolean) ? 'smoke passed' : `smoke FAILED (screenshots and server logs: ${out})`);
process.exit(results.every(Boolean) ? 0 : 1);
