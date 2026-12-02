package setup

const pageHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Invisible College · Setup</title>
<link rel="icon" href="/favicon.svg" type="image/svg+xml"><link rel="icon" href="/favicon-32.png" sizes="32x32" type="image/png"><link rel="apple-touch-icon" href="/apple-touch-icon.png">
<style>
:root{--bg:#f6f4ef;--fg:#1d1b18;--muted:#6b665d;--card:#fff;--line:#ddd7cc;--accent:#8a5a14;--ok:#2f6f3e;--bad:#a33}
@media (prefers-color-scheme:dark){:root{--bg:#16150f;--fg:#ece7dc;--muted:#a49d8f;--card:#211f19;--line:#3a362d;--accent:#e0a84a;--ok:#7cc48c;--bad:#f08080}}
*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--fg);font:16px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:760px;margin:0 auto;padding:32px 16px 64px}h1{font-size:28px;margin:0 0 4px}p.lead{color:var(--muted);margin:0 0 24px}
section{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:20px;margin:0 0 16px}
h2{font-size:18px;margin:0 0 4px}h2 small{color:var(--muted);font-weight:400}.note{color:var(--muted);font-size:14px;margin:4px 0 12px}
label.row{display:flex;gap:12px;align-items:flex-start;padding:8px 0;border-top:1px solid var(--line)}label.row:first-of-type{border-top:0}
.row b{display:block}.row span{color:var(--muted);font-size:14px}
input[type=password],input[type=text]{width:100%;padding:8px 10px;border:1px solid var(--line);border-radius:6px;background:var(--bg);color:var(--fg);font:inherit}
.key{padding:8px 0;border-top:1px solid var(--line)}.key:first-of-type{border-top:0}.key a{color:var(--accent)}
button{background:var(--accent);color:#fff;border:0;border-radius:6px;padding:9px 16px;font:inherit;cursor:pointer}
button[disabled]{opacity:.5;cursor:default}button.ghost{background:transparent;color:var(--accent);border:1px solid var(--line)}
.pick{padding:10px 0;border-top:1px solid var(--line);display:flex;gap:12px;align-items:center;justify-content:space-between;flex-wrap:wrap}.pick:first-child{border-top:0}
.pick .what{flex:1 1 300px;min-width:0;overflow-wrap:anywhere}.pick .what span{color:var(--muted);font-size:14px;display:block}.status{margin-left:12px;font-size:14px}.ok{color:var(--ok)}.bad{color:var(--bad)}
.model{padding:10px 0;border-top:1px solid var(--line)}.model:first-of-type{border-top:0}
.bar{height:8px;background:var(--line);border-radius:4px;overflow:hidden;margin-top:6px}.bar i{display:block;height:100%;background:var(--accent);width:0}
pre{white-space:pre-wrap;font-size:13px;color:var(--muted);max-height:160px;overflow:auto}
.done{font-size:18px}
.role{display:flex;gap:12px;justify-content:space-between;flex-wrap:wrap;padding:8px 0;border-top:1px solid var(--line)}.role:first-child{border-top:0}
.role .what{flex:1 1 260px;min-width:0}.role .what span{display:block;color:var(--muted);font-size:14px}.pin{font-size:12px;color:var(--muted);border:1px solid var(--line);border-radius:10px;padding:0 6px;margin-left:6px}
.offer{border:1px solid var(--accent);border-radius:8px;padding:12px;margin:0 0 12px}.offer h3{margin:0 0 6px;font-size:16px}
h1 .mark{width:44px;height:44px;vertical-align:-9px;margin-right:8px}
.mark .l{stroke:#3a3589}.mark .r{stroke:#8a5d0c}.mark .s{fill:#8a5d0c}.mark .p{fill:#1f1b33}
@media (prefers-color-scheme:dark){.mark .l{stroke:#4fd1e0}.mark .r{stroke:#ffb547}.mark .s{fill:#ffb547}.mark .p{fill:#e2ebf4}}
</style></head><body><main>
<h1><svg class="mark" viewBox="2 2 60 60" aria-hidden="true"><path class="l" d="M4 32 Q32 6 60 32 Q32 58 4 32 Z" fill="none" stroke-width="3.4" stroke-linejoin="round"/><circle class="r" cx="32" cy="32" r="11" fill="none" stroke-width="2.4"/><circle class="p" cx="32" cy="32" r="4.5"/><circle class="s" cx="40.5" cy="24.5" r="2.2"/></svg>Invisible College</h1>
<p class="lead">A few choices before you start. You can change all of them later.</p>

<section id="s-new" hidden><h2 id="new-title">New setup steps</h2>
<p class="note">This version of Invisible College adds these steps. Do them now, or later: the dashboard keeps them under "Get started".</p>
<button id="b-later" class="ghost" title="Go to the dashboard and finish these steps another time">Do it later</button><span class="status" id="st-later"></span></section>

<section id="s-areas" data-step="areas"><h2><span class="num">1. </span>Research areas</h2>
<p class="note">Each area has its own library, graph and chat.</p>
<div id="areas"></div><button id="b-areas" title="Create the ticked research areas">Create these areas</button><span class="status" id="st-areas"></span></section>

<section id="s-keys" data-step="keys"><h2><span class="num">2. </span>API keys <small>(optional now)</small></h2>
<p class="note">The chat and research tools use a hosted model. Keys are stored only on this computer, in a settings file only you can read. Leave a box empty to keep the current key.</p>
<div id="keys"></div><button id="b-keys" title="Store the keys you pasted on this computer">Save keys</button><span class="status" id="st-keys"></span></section>

<section id="s-models" data-step="models"><h2><span class="num">3. </span>Local models</h2>
<p class="note">Search runs on this computer with these models. <span id="free"></span></p>
<div id="models"></div><button id="b-models" title="Download the ticked search models">Download selected</button><span class="status" id="st-models"></span></section>

<section id="s-chat" data-step="chatmodel"><h2><span class="num">4. </span>Models on this computer <small>(optional)</small></h2>
<p class="note">Free, private, and slower than online services. <span id="machine"></span></p>
<div id="rec"></div><div id="found"></div><span class="status" id="st-chat"></span></section>

<section id="s-roles" data-step="roles"><h2><span class="num">5. </span>Which model does what</h2>
<p class="note">Pick who runs each job, or leave it on Automatic and the app picks. You can change this later in System → Models. <a id="roles-change" href="#">Open Models</a></p>
<div id="offers"></div><div id="roles"></div><span class="status" id="st-roles"></span></section>

<section id="s-starter" data-step="starter"><h2><span class="num">6. </span>Starter collection <small>(optional)</small></h2>
<p class="note">Public-domain disclosure records (US government releases) with their text, search index and extracted sightings, ready to explore. No books or copyrighted material.</p>
<p id="starter-what"><b id="starter-name">Install the starter collection</b> <span class="note" id="starter-size"></span></p>
<div class="bar" id="starter-bar" hidden><i></i></div>
<button id="b-starter" title="Download the public records and add them to your library">Install the starter collection</button> <button id="b-starter-skip" class="ghost" title="Leave the starter collection out for now">Skip</button><span class="status" id="st-starter"></span><pre id="starter-log"></pre></section>

<section id="s-feeds" data-step="feeds"><h2><span class="num">7. </span>News feeds <small>(optional)</small></h2>
<p class="note">A research area can follow news sites and blogs, and watch official pages for new releases. A new area starts with its default list; an existing one gets it only when you click Subscribe.</p>
<div id="feeds"></div><span class="status" id="st-feeds"></span></section>

<section id="s-finish"><h2>Finish</h2><p class="note">You can come back to this page from the System menu at any time.</p>
<button id="b-finish" title="Close the setup and go to the dashboard">Open Invisible College</button><span class="status" id="st-finish"></span></section>
</main>
<script>
const T = new URLSearchParams(location.search).get('t') || '';
const q = p => p + (p.includes('?') ? '&' : '?') + 't=' + encodeURIComponent(T);
const $ = id => document.getElementById(id);
const mb = n => n >= 1e9 ? (n/1e9).toFixed(2)+' GB' : (n/1e6).toFixed(n < 1e7 ? 1 : 0)+' MB';
const esc = s => String(s).replace(/[&<>"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]));
async function post(path, body){
  const r = await fetch(q(path), {method:'POST', headers:{'Content-Type':'application/json','X-Setup':'1'}, body: JSON.stringify(body||{})});
  if(!r.ok) throw new Error((await r.text()).trim() || r.statusText);
  return r.json();
}
function status(id, text, ok){ const e=$(id); e.textContent=text; e.className='status '+(ok===false?'bad':ok?'ok':''); }
let S = null, polling = false;
const ONLY = new URLSearchParams(location.search).get('step') || '';
// which steps show: every one on a first run; after an upgrade only the new ones; ?step=ID just that one
function layout(){
  const want = ONLY ? [ONLY] : (S.upgrade ? S.pending : null);
  let n = 0;
  document.querySelectorAll('section[data-step]').forEach(sec => {
    const on = !want || want.includes(sec.dataset.step);
    sec.hidden = !on;
    if (on) sec.querySelector('.num').textContent = (++n) + '. ';
  });
  const nw = $('s-new');
  nw.hidden = !(S.upgrade && !ONLY);
  if (!nw.hidden) $('new-title').textContent = S.pending.length + ' new setup step' + (S.pending.length === 1 ? '' : 's');
  if (S.upgrade || ONLY || S.done) { $('b-finish').textContent = S.upgrade && !ONLY ? 'Done' : 'Back to Invisible College'; document.querySelector('#s-finish .note').textContent = S.upgrade && !ONLY ? 'Steps you leave out stay on the dashboard under "Get started".' : 'You can come back to this page from the System menu at any time.'; }
  document.querySelector('p.lead').textContent = S.upgrade && !ONLY ? 'Welcome back. This version has a few new things to set up.' : ONLY ? 'One step of the setup.' : 'A few choices before you start. You can change all of them later.';
}
function renderFeeds(){
  const F = S.feeds || [];
  $('feeds').innerHTML = F.length ? F.map(f => '<div class="pick"><div class="what"><b>'+esc(f.title)+': '+esc(f.pack)+'</b><span>'+esc(f.summary)+': '+esc((f.sources||[]).join(', '))+'</span></div>'+
    (f.have ? '<span class="ok">subscribed ('+f.have+' feed'+(f.have===1?'':'s')+')</span>' : '<button data-feeds="'+esc(f.area)+'" title="Add the default news feeds to this research area">Subscribe</button>')+'</div>').join('')
    : '<p class="note">None of your research areas has a default list yet. You can add feeds on each area\'s News page.</p>';
  document.querySelectorAll('[data-feeds]').forEach(b => b.onclick = async () => {
    b.disabled = true;
    try { const r = await post('/setup/api/feeds', {area:b.dataset.feeds}); status('st-feeds', r.message, true); await load(); }
    catch(e){ status('st-feeds', e.message, false); b.disabled = false; } });
}
async function load(){
  S = await (await fetch(q('/setup/api/state'))).json();
  layout(); renderFeeds();
  $('areas').innerHTML = (S.areas||[]).map(a => '<label class="row"><input type="checkbox" name="area" value="'+esc(a.name)+'"'+(a.selected?' checked':'')+'><div><b>'+esc(a.title)+(a.created?' <span class="ok">(created)</span>':'')+'</b><span>'+esc(a.subtitle||'')+'</span></div></label>').join('');
  $('keys').innerHTML = S.keys.map(k => '<div class="key"><b>'+esc(k.label)+'</b> '+(k.set?'<span class="ok">saved</span>':'')+'<div class="note">'+esc(k.help)+' · <a href="'+esc(k.url)+'" target="_blank" rel="noopener">get a key</a></div><input type="password" autocomplete="off" data-env="'+esc(k.env)+'" placeholder="'+(k.set?'(saved, leave empty to keep)':'paste the key')+'"></div>').join('');
  renderModels(); renderChat(); renderStarter(); renderRoles();
}
let rolesHTML = '';
function renderRoles(){
  const R = S.roles || {}; const roles = R.roles || [];
  $('roles-change').href = q('/system/models') + '#roles';
  if (S.roles_html) {
    // the same component as System → Models (its script runs once); not redrawn while a row is being changed
    const box = $('roles');
    if (S.roles_html !== rolesHTML && !box.querySelector('[data-dirty]') && !box.contains(document.activeElement)) {
      rolesHTML = S.roles_html; $('offers').innerHTML = ''; box.innerHTML = S.roles_html;
      box.querySelectorAll('script:not([type])').forEach(old => { const n = document.createElement('script'); n.textContent = old.textContent; old.replaceWith(n); });
    }
    return;
  }
  $('roles').innerHTML = roles.map(r => '<div class="role" data-role="'+esc(r.id)+'"><div class="what"><b>'+esc(r.label)+'</b>'+(r.mode==='pinned'?'<span class="pin">your choice</span>':'')+'<span>'+esc(r.what)+'</span></div><div><b>'+esc(r.name)+'</b>'+
    (r.problem ? ' <span class="bad">'+esc(r.problem)+'</span>' : ' <span class="ok">ready</span>')+(r.why?'<span class="note" style="display:block;margin:0">'+esc(r.why)+'</span>':'')+
    ' <a href="'+esc(q('/system/models'))+'#roles">Change</a></div></div>').join('') || '<p class="note">Create a research area first.</p>';
  $('offers').innerHTML = (R.offers||[]).map(o => '<div class="offer" data-provider="'+esc(o.Provider)+'"><h3>'+esc(o.Label)+' key works. Suggested models for your roles:</h3>'+
    '<p class="note">'+((o.Filled||[]).length ? 'Only the roles that had nothing that could run were given its models; the others keep theirs until you choose.' : 'Nothing changes until you choose: your roles keep their models.')+'</p>'+
    (o.Filled||[]).map(f => '<div class="role filled"><div class="what"><b>Chosen for you: '+esc(f.RoleLabel)+'</b><span>it had no model that could run, so it now uses '+esc(f.Name)+'</span></div><div><button class="ghost" data-ra="undo" data-role="'+esc(f.Role)+'" title="Take this model off the job again">Undo</button></div></div>').join('')+
    (o.Suggestions||[]).map(g => '<div class="role"><div class="what"><b>'+esc(g.RoleLabel)+': '+esc(g.Name)+'</b><span>'+esc(g.Why)+' · '+esc(g.Cost)+' · '+
      esc(!g.Replaces ? 'already in use' : g.Pinned ? 'you chose '+g.Current+'; switch?' : 'now: '+g.Current)+'</span></div><div>'+
      '<button class="ghost" data-ra="use" data-role="'+esc(g.Role)+'" data-id="'+esc(g.ID)+'" title="Always use this model for this job">Use for this role</button> <button class="ghost" data-ra="auto" data-role="'+esc(g.Role)+'" data-provider="'+esc(o.Provider)+'" data-hash="'+esc(o.Hash)+'" title="Let the app choose the model for this job">Let Automatic decide</button></div></div>').join('')+
    '<div style="margin-top:8px"><button data-ra="all" data-provider="'+esc(o.Provider)+'" data-hash="'+esc(o.Hash)+'" title="Use each suggested model for its job">Apply all suggestions</button> <button class="ghost" data-ra="dismiss" data-provider="'+esc(o.Provider)+'" data-hash="'+esc(o.Hash)+'" title="Hide these suggestions and keep your models as they are">Not now</button></div></div>').join('');
  document.querySelectorAll('[data-ra]').forEach(b => b.onclick = async () => {
    try { await post('/setup/api/role', {Do:b.dataset.ra, Role:b.dataset.role||'', ID:b.dataset.id||'', Provider:b.dataset.provider||'', Hash:b.dataset.hash||''});
      status('st-roles', {use:'pinned', auto:'Automatic', all:'suggestions applied', dismiss:'nothing changed', undo:'undone'}[b.dataset.ra], true); await load(); }
    catch(e){ status('st-roles', e.message, false); } });
}
function renderChat(){
  const M = S.machine || {}; const r = M.recommend;
  $('machine').textContent = 'This computer: ' + (M.gpu||'CPU only') + (M.ram_mb ? ', ' + (M.ram_mb/1024).toFixed(0) + ' GB of memory' : '') + '.';
  const isDef = ref => M.default === ref ? ' <span class="ok">(your default)</span>' : '';
  let h = '';
  if (r) {
    const p = S.progress['chat:'+r.id] || {}; const busy = p.status==='queued'||p.status==='downloading';
    const pct = p.total ? Math.floor(100*p.done/p.total) : 0;
    h += '<div class="pick"><div class="what"><b>Recommended: '+esc(r.label)+'</b>'+isDef('local/'+r.id)+'<span>'+esc(r.why)+'. '+esc(r.note)+' Download '+mb(r.size)+' from huggingface.co/'+esc(r.repo)+'; licence <a href="'+esc(r.licence_url)+'" target="_blank" rel="noopener">'+esc(r.licence)+'</a>.</span>'+
      (busy||p.status ? '<span>'+esc(p.status&&p.status.startsWith('failed')?p.status+' (click again to resume)':(p.status||'')+(busy?' '+pct+'%':''))+'</span><div class="bar"><i style="width:'+(p.status==='done'?100:pct)+'%"></i></div>' : '')+
      '</div>'+(r.installed ? '<span class="ok">installed</span>' : '<button data-dl="'+esc(r.id)+'" title="Download this model to run on this computer"'+(busy?' disabled':'')+'>Download</button>')+'</div>';
  }
  for (const sv of (M.servers||[])) for (const m of (sv.models||[])) {
    const alias = (sv.kind+'-'+m.id.split('/').pop().replace(/\.gguf$/i,'')).toLowerCase().replace(/[^a-z0-9.-]+/g,'-');
    h += '<div class="pick"><div class="what"><b>'+esc(m.id)+'</b><span>running in '+esc(sv.name)+': ready to use</span></div></div>';
  }
  const lib = new Set((M.library||[]).map(m => m.path));
  for (const f of (M.files||[])) {
    h += '<div class="pick"><div class="what"><b>'+esc(f.name)+'</b>'+isDef('local/'+f.id)+'<span>in '+(f.source==='ollama'?'Ollama':'LM Studio')+'\'s folder, '+mb(f.size)+': ready to use</span></div></div>';
  }
  if ((M.servers||[]).length || (M.files||[]).length) h = '<p class="note" style="margin:8px 0 0">Found on this computer: choose them for a job in the next step.</p>' + h;
  $('rec').innerHTML = h || '<p class="note">No recommendation for this computer.</p>';
  if (S.chat_note) status('st-chat', S.chat_note, true);
  document.querySelectorAll('[data-dl]').forEach(b => b.onclick = async () => {
    try { await post('/setup/api/chatmodel', {id:b.dataset.dl}); status('st-chat','downloading…'); poll(); } catch(e){ status('st-chat', e.message, false); } });
  document.querySelectorAll('[data-srv],[data-file]').forEach(b => b.onclick = async () => {
    try { const r = await post('/setup/api/usemodel', JSON.parse(b.dataset.srv||b.dataset.file)); status('st-chat', 'added: '+(r.note||'available to your roles'), true); await load(); } catch(e){ status('st-chat', e.message, false); } });
}
function renderStarter(){
  const st = S.starter || {};
  $('starter-name').textContent = 'Install the starter collection' + (st.summary ? ' (' + st.summary + (st.size && st.source==='feed' ? '' : '') + ')' : '');
  $('starter-size').textContent = !st.available ? (st.error || 'not available yet') : (st.installed ? st.installed : (st.licence ? 'Licence: ' + st.licence : ''));
  $('b-starter').disabled = !st.available || String(st.installed||'').startsWith('installed');
  const d = st.download; const bar = $('starter-bar');
  if (d && d.total) { bar.hidden = false; bar.firstChild.style.width = (d.status==='done'?100:Math.floor(100*d.done/d.total))+'%'; }
  $('starter-log').textContent = (st.lines||[]).join('\n');
}
function renderModels(){
  $('free').textContent = S.free ? 'Free disk space: '+mb(S.free)+'.' : '';
  $('models').innerHTML = S.models.map(m => {
    const p = S.progress[m.name] || {}; const pct = m.present||p.status==='done' ? 100 : (p.total ? Math.floor(100*p.done/p.total) : 0);
    const st = m.present||p.status==='done' ? '<span class="ok">downloaded</span>' : p.status ? esc(p.status.startsWith('failed')?p.status:p.status+' '+pct+'%') : '';
    return '<div class="model"><label><input type="checkbox" name="model" value="'+esc(m.name)+'"'+((m.needed&&!m.present)?' checked':'')+(m.present?' disabled':'')+'> <b>'+esc(m.label)+'</b> · '+mb(m.size)+' '+st+'</label><div class="bar"><i style="width:'+pct+'%"></i></div></div>';
  }).join('');
}
async function poll(){
  if (polling) return; polling = true;
  while (true){
    await new Promise(r => setTimeout(r, 800));
    const s = await (await fetch(q('/setup/api/state'))).json();
    S.progress = s.progress; S.models = s.models; S.machine = s.machine; S.starter = s.starter; S.chat_note = s.chat_note; S.roles = s.roles; renderModels(); renderChat(); renderStarter(); renderRoles();
    const busy = Object.values(s.progress).some(p => p.status==='queued'||p.status==='downloading') || (s.starter && (s.starter.lines||[]).length && !['done'].includes(s.starter.lines.slice(-1)[0]) && !String(s.starter.lines.slice(-1)[0]).startsWith('failed'));
    if (!busy) break;
  }
  polling = false;
}
$('b-areas').onclick = async () => {
  const names = [...document.querySelectorAll('input[name=area]:checked')].map(e => e.value);
  status('st-areas', 'creating… (the first time takes a minute)'); $('b-areas').disabled = true;
  try { await post('/setup/api/areas', {areas:names}); status('st-areas', 'ready', true); await load(); }
  catch(e){ status('st-areas', e.message, false); } finally { $('b-areas').disabled = false; }
};
$('b-keys').onclick = async () => {
  const body = {}; document.querySelectorAll('input[data-env]').forEach(e => { if (e.value.trim()) body[e.dataset.env] = e.value.trim(); });
  try { const r = await post('/setup/api/keys', body); status('st-keys', r.saved.length ? 'saved' : 'nothing to save', true); await load(); }
  catch(e){ status('st-keys', e.message, false); }
};
$('b-models').onclick = async () => {
  const names = [...document.querySelectorAll('input[name=model]:checked')].map(e => e.value);
  try { const r = await post('/setup/api/models', {names}); status('st-models', r.queued ? 'downloading…' : 'nothing to download', true); poll(); }
  catch(e){ status('st-models', e.message, false); }
};
$('b-starter').onclick = async () => {
  try { await post('/setup/api/starter'); status('st-starter', 'downloading and installing…'); poll(); }
  catch(e){ status('st-starter', e.message, false); }
};
$('b-starter-skip').onclick = async () => {
  try { await post('/setup/api/starter/skip'); status('st-starter', 'skipped: you can install it later from this page', true); }
  catch(e){ status('st-starter', e.message, false); }
};
$('b-later').onclick = async () => {
  try { await post('/setup/api/later'); location.href = q('/'); }
  catch(e){ status('st-later', e.message, false); }
};
$('b-finish').onclick = async () => {
  if (ONLY && S.done) { location.href = q('/'); return; }
  try { await post('/setup/api/finish'); location.href = q('/'); }
  catch(e){ status('st-finish', e.message, false); }
};
const FLASH = new URLSearchParams(location.search).get('flash');
load().then(() => { if (FLASH) { status('st-roles', FLASH.replace(/^!/, ''), !FLASH.startsWith('!')); $('s-roles').scrollIntoView(); } }).catch(e => document.querySelector('main').insertAdjacentHTML('beforeend', '<p class="bad">'+esc(e.message)+'</p>'));
</script></body></html>`
