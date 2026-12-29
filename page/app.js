'use strict';

const $ = (id) => document.getElementById(id);

// edl puts a token after the # of the address. Without it, edl answers nothing.
let token = location.hash.slice(1);
try {
  if (token) {
    sessionStorage.setItem('edl-token', token);
    history.replaceState(null, '', location.pathname);
  } else {
    token = sessionStorage.getItem('edl-token') || '';
  }
} catch {
  // No storage: the page works until it is reloaded.
}

class Gone extends Error {}

async function api(path, body) {
  let response;
  try {
    response = await fetch('/api/' + path, {
      method: body ? 'POST' : 'GET',
      headers: { 'X-Edl-Token': token, 'Content-Type': 'application/json' },
      body: body ? JSON.stringify(body) : undefined,
      cache: 'no-store',
    });
  } catch {
    throw new Gone();
  }
  if (response.status === 403) throw new Gone();
  const data = await response.json().catch(() => ({}));
  if (!response.ok) throw new Error(data.error || 'edl could not do that.');
  return data;
}

function view(name) {
  for (const id of ['form', 'run', 'lost']) $(id).hidden = id !== name;
}

function lost(title, text) {
  clearTimeout(timer);
  $('lost-title').textContent = title || 'edl is not running any more';
  $('lost-text').textContent = text || 'Run edl --ui in a terminal to open it again.';
  document.title = 'edl';
  view('lost');
}

function fail(err, where) {
  if (err instanceof Gone) return lost();
  where.textContent = err.message;
  where.hidden = false;
}

// The same words as on the command line.
function bytes(n) {
  if (n >= 2 ** 30) return (n / 2 ** 30).toFixed(2) + ' GB';
  if (n >= 2 ** 20) return (n / 2 ** 20).toFixed(1) + ' MB';
  return Math.floor(n / 1024) + ' KB';
}

function short(seconds) {
  const s = Math.round(seconds);
  const two = (n) => String(n).padStart(2, '0');
  if (s >= 3600) return Math.floor(s / 3600) + 'h' + two(Math.floor(s / 60) % 60) + 'm';
  if (s >= 60) return Math.floor(s / 60) + 'm' + two(s % 60) + 's';
  return s + 's';
}

// The form

function request() {
  return {
    link: $('link').value.trim(),
    output: $('output').value.trim(),
    connections: Number($('connections').value) || 0,
    sha256: $('sha256').value.trim(),
    force: $('force').checked,
    app: $('app').value.trim(),
    noHeroku: $('no-heroku').checked,
  };
}

function mistake() {
  const r = request();
  const typed = $('connections').value.trim();
  if (!r.link) return ['link', 'Paste a download link first.'];
  if (typed && !(Number.isInteger(Number(typed)) && typed >= 1 && typed <= 64)) {
    return ['connections', 'Connections must be a whole number from 1 to 64, or empty.'];
  }
  if (r.sha256 && !/^[0-9a-fA-F]{64}$/.test(r.sha256)) {
    return ['sha256', 'A SHA-256 checksum has 64 characters, 0-9 and a-f.'];
  }
  return null;
}

// download sends the form as it is now. What is wrong with it shows in the form.
async function download() {
  const problem = $('form-problem');
  problem.hidden = true;
  const wrong = mistake();
  if (wrong) {
    view('form');
    $(wrong[0]).focus();
    problem.textContent = wrong[1];
    problem.hidden = false;
    return;
  }
  $('download').disabled = $('retry').disabled = true;
  try {
    await api('download', request());
    startWatching();
  } catch (err) {
    view('form');
    fail(err, problem);
  }
  $('download').disabled = $('retry').disabled = false;
}

$('form').addEventListener('submit', (event) => {
  event.preventDefault();
  download();
});

$('link').addEventListener('keydown', (event) => {
  if (event.key === 'Enter' && !event.shiftKey) {
    event.preventDefault();
    $('form').requestSubmit();
  }
});

// A download

let timer;
let last = null; // what edl said most recently
let said = ''; // the messages on the page
const gaps = new Map(); // the missing parts on the page, by where each one ends

function startWatching(download) {
  for (const gap of gaps.values()) gap.remove();
  gaps.clear();
  last = null;
  $('stop').disabled = false;
  $('stop').textContent = 'Stop';
  $('new-link').value = '';
  draw(download || { state: 'running', dest: '', size: -1, received: 0, speed: 0, connections: 0, messages: [], problem: '' });
  view('run');
  timer = setTimeout(watch, 150);
}

async function watch() {
  clearTimeout(timer);
  let download;
  try {
    download = (await api('state')).download;
  } catch {
    return lost();
  }
  if (!download) return view('form');
  draw(download);
  if (download.state === 'running') timer = setTimeout(watch, 400);
}

function draw(d) {
  const running = d.state === 'running';
  const done = d.state === 'done';
  const cut = Math.max(d.dest.lastIndexOf('/'), d.dest.lastIndexOf('\\'));
  const name = d.dest.slice(cut + 1);
  const percent = d.size > 0 ? Math.floor((d.received / d.size) * 100) : -1;

  $('file').textContent = name || (running ? 'Connecting' : 'Not downloaded');
  $('percent').textContent = percent < 0 || (!running && !done) ? '' : percent + '%';
  $('where').textContent = 'Saving to ' + d.dest.slice(0, Math.max(cut, 1));
  $('where').hidden = !name || !running;
  $('status').textContent = sentence(d, name);
  $('status').hidden = !$('status').textContent;
  document.title = (done ? 'Done: ' : running && percent >= 0 ? percent + '% ' : '') + (name || 'edl');

  drawMap(d);

  const asking = running && d.needsLink;
  if (asking && $('renew').hidden) setTimeout(() => $('new-link').focus());
  $('renew').hidden = !asking;

  $('problem').textContent = d.problem;
  $('problem').hidden = !d.problem;
  $('problem').classList.toggle('calm', d.state === 'stopped'); // asked for, so nothing is wrong

  // When it is done, the last thing edl said is the status line above.
  const messages = done ? d.messages.slice(0, -1) : d.messages;
  const text = messages.join('\n');
  if (text !== said) {
    said = text;
    const list = $('messages');
    list.replaceChildren(...messages.map((m) => Object.assign(document.createElement('li'), { textContent: m })));
    list.scrollTop = list.scrollHeight;
  }

  $('stop').hidden = !running;
  $('show').hidden = !done;
  $('again').hidden = running;
  $('again').textContent = done ? 'Download another file' : 'Change the options';
  $('retry').hidden = running || done;
  $('retry').textContent = d.state === 'stopped' ? 'Continue' : 'Try again';
  last = d;
}

function sentence(d, name) {
  if (d.state === 'done') return d.messages[d.messages.length - 1] || 'Saved.';
  if (d.state !== 'running') return '';
  if (!name) return 'Asking the server about the file.';
  const speed = bytes(d.speed) + '/s';
  if (d.size < 0) return `${bytes(d.received)} so far, at ${speed}. The server did not say how big the file is.`;
  if (d.received >= d.size) return 'Checking the file.';
  const so = `${bytes(d.received)} of ${bytes(d.size)}`;
  if (d.speed <= 1024) return so + '. Waiting for data.';
  const on = d.connections === 1 ? '1 connection' : d.connections + ' connections';
  return `${so}, at ${speed} on ${on}. About ${short((d.size - d.received) / d.speed)} left.`;
}

function drawMap(d) {
  const map = $('map');
  const running = d.state === 'running';
  const sized = d.size > 0;
  map.classList.toggle('unknown', running && !sized);
  map.classList.toggle('done', d.state === 'done');
  map.classList.toggle('halted', !running && d.state !== 'done');
  if (sized) map.setAttribute('aria-valuenow', Math.floor((d.received / d.size) * 100));
  else map.removeAttribute('aria-valuenow');

  let todo = d.todo || [];
  if (d.state === 'done' || !sized) todo = [];
  else if (!todo.length && d.received < d.size) todo = [[d.received, d.size, 'rest']];

  const seen = new Set();
  for (const [from, to, key = to] of todo) {
    seen.add(key);
    let gap = gaps.get(key);
    if (!gap) {
      gap = document.createElement('i');
      gap.from = from;
      gaps.set(key, gap);
      map.append(gap);
    }
    gap.classList.toggle('live', running && from > gap.from); // data arrived since the last look
    gap.from = from;
    gap.style.left = (from / d.size) * 100 + '%';
    gap.style.width = ((to - from) / d.size) * 100 + '%';
  }
  for (const [key, gap] of gaps) {
    if (!seen.has(key)) {
      gap.remove();
      gaps.delete(key);
    }
  }
}

$('stop').addEventListener('click', async () => {
  $('stop').disabled = true;
  $('stop').textContent = 'Stopping';
  try {
    await api('stop', {});
  } catch (err) {
    fail(err, $('problem'));
  }
});

$('show').addEventListener('click', async () => {
  try {
    await api('show', {});
  } catch (err) {
    fail(err, $('problem'));
  }
});

$('retry').addEventListener('click', download);

$('again').addEventListener('click', () => {
  if (last && last.state === 'done') {
    $('link').value = '';
    $('sha256').value = '';
  }
  $('form-problem').hidden = true;
  document.title = 'edl';
  view('form');
  $('link').focus();
});

$('renew').addEventListener('submit', async (event) => {
  event.preventDefault();
  const link = $('new-link').value.trim();
  if (!link) return $('new-link').focus();
  try {
    await api('link', { link });
    $('new-link').value = '';
  } catch (err) {
    if (err instanceof Gone) lost();
    // Otherwise edl stopped waiting, and the page shows why on the next look.
  }
});

// Start

(async () => {
  if (!token) {
    return lost('This address is not complete', 'Use the whole address that edl printed in the terminal.');
  }
  try {
    const setup = await api('setup');
    $('version').textContent = setup.version;
    $('output').placeholder = setup.folder;
    const f = setup.form;
    $('link').value = f.link;
    $('output').value = f.output;
    $('connections').value = f.connections || '';
    $('sha256').value = f.sha256;
    $('force').checked = f.force;
    $('app').value = f.app;
    $('no-heroku').checked = f.noHeroku;

    const { download } = await api('state');
    if (download && download.state === 'running') return startWatching(download);
    view('form');
    $('link').focus();
  } catch {
    lost();
  }
})();
