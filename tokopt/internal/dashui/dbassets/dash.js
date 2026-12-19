(() => {
'use strict'
const $ = (s, root=document) => root.querySelector(s)
const all = (s, root=document) => [...root.querySelectorAll(s)]
const modal = $('#modal'), progress = $('#progress')
$('#close').onclick=()=>modal.close()
let live = false, token, pending = false, refreshing = false, timer
function toast(text) {
  $('#toast').textContent = text
  clearTimeout(timer)
  timer = setTimeout(() => $('#toast').textContent = '', 4000)
}
function fail(e) {
  $('#error').hidden = false
  $('#error p').textContent = e.message
  $('#error button').dataset.copy = document.title+' · '+$('.tools small').textContent+' · '+e.message
  $('#error').scrollIntoView({block:'nearest'})
}
function navigate() {
  const hash = location.hash.slice(1)
  const alias = {trends:'spend', plan:'fix', coach:'fix', manage:'settings', health:'settings', hooks:'settings'}
  const link = all('[data-tab]').find(a => a.dataset.tab === (alias[hash] || hash)) || $('nav a')
  for (const a of all('[data-tab]')) {
    if (a === link) a.setAttribute('aria-current','page')
    else a.removeAttribute('aria-current')
    $('#'+a.dataset.tab).hidden = a !== link
  }
  $('#title').textContent = link.textContent.trim()
  $('#subtitle').textContent = link.dataset.hint
  modal.close()
  window.scrollTo(0,0)
}
addEventListener('hashchange', navigate)
navigate()
for (const [index, link] of all('#today .line[href="#fix"]').entries()) {
  link.onclick=()=>setTimeout(()=>{
    const box=all('[data-fix]')[index]
    box?.focus()
    box?.scrollIntoView({block:'center'})
  },80)
}
function theme(dark) {
  document.documentElement.classList.toggle('dark',dark)
  $('#theme').setAttribute('aria-pressed',String(dark))
}
let pref
try { pref = localStorage.getItem('to-theme') } catch {}
theme(pref ? pref==='dark' : matchMedia('(prefers-color-scheme: dark)').matches)
$('#theme').onclick = () => {
  const dark = !document.documentElement.classList.contains('dark')
  theme(dark)
  try { localStorage.setItem('to-theme',dark?'dark':'light') } catch {}
}

function windowFor(section, id) {
  const windows = all('[data-window]',section)
  const current = windows.find(el => el.dataset.window === id)
  if (!current) return false
  for (const el of windows) el.hidden = el !== current
  for (const el of all('[data-period]',section)) el.setAttribute('aria-pressed',String(el.dataset.period===id))
  for (const el of all('[data-total]',section)) el.hidden = el.dataset.total !== id
  for (const el of all('[data-day]',section)) el.hidden = el.dataset.day < current.dataset.first
  return true
}
let wanted
try { wanted=sessionStorage.getItem('studio-period'); sessionStorage.removeItem('studio-period') } catch {}
for (const section of [$('#today'),$('#spend')]) {
  const ids = all('[data-window]',section).map(x=>x.dataset.window)
  windowFor(section, section.id==='today'?'14':wanted||'30') || windowFor(section,ids.filter(x=>x!=='all').pop()||'all')
}
function jump(date) {
  const day = all('[data-day]').find(el=>el.dataset.day===date)
  if (!day) return toast('La fecha queda fuera del historial cargado.')
  if (day.hidden) windowFor($('#spend'),'all')
  day.open = true
  if (location.hash!=='#spend') location.hash='spend'
  setTimeout(()=>{ $('summary',day).focus(); day.scrollIntoView({block:'center'}) },60)
}
$('#jump').onchange = e=>jump(e.target.value)
$('#filter').onchange = e=>{
  for (const row of all('[data-kind]')) if(row.dataset.kind!=='feature') row.hidden=!!e.target.value && row.dataset.kind!==e.target.value
}
function preview(text, notes=false) {
  $('#modal textarea').value = text
  $('#notes').hidden = !notes
  $('#notes textarea').value = ''
  $('#message').textContent = ''
  modal.showModal()
}
const chosen = ()=>all('[data-fix]:checked')
for (const box of all('[data-fix]')) box.onchange=()=>$('#prompt').disabled=!chosen().length
$('#prompt').onclick=()=>preview('Revisa estas oportunidades. Verifica los datos y explica el impacto antes de cambiar archivos o configuración.\n\n'+chosen().map(el=>'• '+el.dataset.fix).join('\n'),true)
$('#copy').onclick=async()=>{
  const field=$('#modal textarea')
  field.value=[field.value,$('#notes textarea').value].filter(Boolean).join('\n\n')
  $('#notes textarea').value=''
  try { await navigator.clipboard.writeText(field.value); $('#message').textContent='Copiado' }
  catch { field.select(); $('#message').textContent='Pulsa Ctrl+C para copiar.' }
}

async function request(path,body,retry=true) {
  if (body && !token) {
    token=(await request('/api/token')).token
    if (!token) throw Error('No se pudo validar la conexión local.')
  }
  const res=await fetch(path,body?{method:'POST',headers:{'Content-Type':'application/json','X-TO-Token':token},body:JSON.stringify(body)}:{cache:'no-store'})
  if (body && retry && res.status===403) { token=null; return request(path,body,false) }
  if (!res.ok) throw Object.assign(Error(path+' · HTTP '+res.status),{status:res.status})
  const result=await res.json()
  if (result.ok===false) throw Error('Operación rechazada · '+path)
  return result
}
const sleep=ms=>new Promise(resolve=>setTimeout(resolve,ms))
async function regenerate(id) {
  if (!live) return toast('Abre el servidor local para ampliar el historial.')
  if (pending) return
  pending=true
  $('#error').hidden=true
  progress.textContent='Actualizando…'
  const end=Date.now()+360000
  try {
    let job
    while (!job) {
      try { job=await request('/api/regenerate',id?{days:id==='all'?id:Number(id)}:{}) }
      catch(e) {
        if(e.status!==409 || Date.now()>=end) throw e
        progress.textContent='Esperando a que termine otra actualización…'
        await sleep(2000)
      }
    }
    while(job.job_id) {
      await sleep(1000)
      const state=await request('/api/regenerate/status',{job_id:job.job_id})
      if(state.state==='done') break
      if(state.state!=='running') throw Error('La actualización no se completó.')
      progress.textContent=state.progress||'Actualizando…'
    }
    if(id) {
      try { sessionStorage.setItem('studio-period',id) } catch {}
      location.hash='spend'
    }
    location.reload()
  } catch(e) { fail(e) }
  finally { pending=false; progress.textContent='' }
}
$('#refresh').onclick=()=>regenerate()
$('#load').onclick=()=>regenerate('all')
async function toggle(button) {
  if (!live || pending) return
  const kind=button.closest('[data-kind]').dataset.kind
  const name=button.dataset.name, enabled=button.getAttribute('aria-checked')!=='true'
  pending=true
  try {
    if(kind==='feature') {
      const result=await request('/api/v5/toggle',{name,enabled})
      if(typeof result.v5_features?.[name]?.enabled!=='boolean') throw Error('Cambio sin confirmar.')
      for(const b of all('[data-kind="feature"] button')) {
        const value=result.v5_features[b.dataset.name]?.enabled
        if(typeof value==='boolean') b.setAttribute('aria-checked',String(value))
      }
    } else {
      const skill=kind==='Skill'
      const path=skill?(enabled?'/api/skill/restore':'/api/skill/archive'):(enabled?'/api/mcp/enable':'/api/mcp/disable')
      const {manage}=await request(path,{name})
      const group=skill?manage?.skills:manage?.mcp_servers
      if(!group?.[enabled?'active':skill?'archived':'disabled']?.some(row=>row.name===name)) throw Error('Cambio sin confirmar. Actualiza la página.')
      button.setAttribute('aria-checked',String(enabled))
    }
    $('#restart').hidden=false
    toast('Cambio guardado. Reinicia Claude Code.')
  } finally { pending=false }
}
async function turns(button) {
  button.disabled=true
  try {
    const data=await request('/api/session-turns',{jsonl_path:button.dataset.turns})
    const pre=document.createElement('pre')
    pre.textContent=data.turns.map(t=>[
      '#'+t.turn_index,t.model,'Entrada '+t.input_tokens,'Salida '+t.output_tokens,
      'Caché leída '+t.cache_read,'Creada '+t.cache_creation,'Pausa '+(t.gap_since_prev_seconds??t.gap_seconds??'—')+' s',
      (t.tools_used||[]).join(', '),'$'+t.cost_usd
    ].join(' · ')).join('\n') || 'Sin llamadas.'
    button.replaceWith(pre)
  } finally { button.disabled=false }
}
document.addEventListener('click',async e=>{
  const el=e.target.closest('button,[data-jump]')
  if(!el) return
  const d=el.dataset
  try {
    if(d.jump) { e.preventDefault(); jump(d.jump) }
    if(d.copy) preview(d.copy)
    if(d.period && !windowFor(el.closest('section'),d.period)) await regenerate(d.period)
    if(d.turns) await turns(el)
    if(d.name) await toggle(el)
  } catch(err) { fail(err) }
})
async function update() {
  if(refreshing || document.hidden) return
  refreshing=true
  try {
    const {savings:s,runway,cache_health:cache}=await request('/api/savings')
    const saved=s?.overall_headline?.usd??s?.counted_headline?.usd??s?.since_install?.total_usd
    if(Number.isFinite(saved)) $('[data-stat=save]').textContent='$'+saved.toFixed(2)
    if(Number.isFinite(s?.savings_headline?.usd_30d)) $('[data-stat=save] + small').textContent='$'+s.savings_headline.usd_30d.toFixed(2)+' en 30 días'
    const gain=Number.isFinite(saved) && s?.since_install?.spend_usd>0 ? 100*saved/s.since_install.spend_usd : s?.capacity_gain?.pct
    if(Number.isFinite(gain)) {
      $('#weekly').dataset.gain=gain
      $('[data-stat=bolt]').textContent='+'+Math.round(gain)+'%'
      $('[data-stat=bolt] + small').textContent='≈ '+Math.round(1.68*gain)+' h extra por semana'
    }
    for(const el of all('[data-meter]')) {
      const k=el.dataset.meter
      if(!k) continue
      const x=k==='cache'?(cache?.overall_cache_hit_rate??NaN)*100:runway?.windows?.find(w=>w.key===k)?.used_pct
      if(!Number.isFinite(x)) continue
      $('b',el).textContent=$('title',el).textContent=Math.round(x)+'%'
      $('rect',el).setAttribute('width',Math.max(0,Math.min(x,100))+'%')
      if(k==='seven_day') {
        const gain=$('#weekly').dataset.gain
        $('#weekly').textContent='Semana '+Math.round(x)+'% usada'+(gain?' · sin optimización ≈ '+Math.round(x*(1+Number(gain)/100))+'%':'')
      }
    }
  } catch { $('#connection').textContent='Sin actualizar · última captura' }
  finally { refreshing=false }
}
if(/^https?:$/.test(location.protocol)) request('/api/health').then(data=>{
  if (!data.ok) return
  live=true
  $('#connection').textContent='Servidor local conectado'
  for(const button of all('#refresh,#load,[data-name],[data-turns]')) button.disabled=false
  addEventListener('focus',update)
  setInterval(update,60000)
  update()
}).catch(()=>toast('Servidor sin conexión. Vista de solo lectura.'))
})()
