"use strict";

const paths = {
  grid:'<rect x="3" y="3" width="7" height="7" rx="1"/><rect x="14" y="3" width="7" height="7" rx="1"/><rect x="3" y="14" width="7" height="7" rx="1"/><rect x="14" y="14" width="7" height="7" rx="1"/>',
  shield:'<path d="M12 22s7-3 7-10V5l-7-3-7 3v7c0 7 7 10 7 10z"/><path d="m9 12 2 2 4-4"/>',
  trace:'<circle cx="6" cy="5" r="2"/><circle cx="6" cy="19" r="2"/><circle cx="18" cy="12" r="2"/><path d="M6 7v10m0-5h10"/>',
  balance:'<path d="M12 3v17M5 20h14M4 7h16M4 7 1 14h6L4 7Zm16 0-3 7h6l-3-7Z"/>',
  pulse:'<path d="M2 12h5l3-7 4 14 3-7h5"/>',
  workspace:'<rect x="3" y="6" width="18" height="14" rx="2"/><path d="M8 6V4h8v2M3 12h18m-11 0v2h4v-2"/>',
  chevron:'<path d="m9 18 6-6-6-6"/>',
  refresh:'<path d="M20 7v5h-5M4 17v-5h5M5 9a8 8 0 0 1 13-3l2 4M19 15a8 8 0 0 1-13 3l-2-4"/>',
  close:'<path d="m6 6 12 12M18 6 6 18"/>',
  check:'<path d="m5 12 4 4L19 6"/>',
  blocked:'<circle cx="12" cy="12" r="9"/><path d="m6 6 12 12"/>',
  alert:'<path d="M12 3 2 20h20L12 3Zm0 6v4m0 3v.1"/>',
  arrow:'<path d="M4 12h15m-5-5 5 5-5 5"/>',
  download:'<path d="M12 3v12m-4-4 4 4 4-4M4 16v4h16v-4"/>',
  list:'<path d="M8 6h12M8 12h12M8 18h12M4 6h.01M4 12h.01M4 18h.01"/>'
};
const icon = name => '<svg viewBox="0 0 24 24" aria-hidden="true">' + paths[name] + '</svg>';
const view = document.querySelector("#view");
const actions = document.querySelector("#page-actions");
const status = document.querySelector("#status");
const dialog = document.querySelector("#connect");
const connectError = document.querySelector("#connect-error");
document.querySelectorAll("[data-icon]").forEach(el => { el.innerHTML = icon(el.dataset.icon); });

const demoIDs = Array.from({length: 6}, (_, i) => "demo-" + String(i + 1).padStart(3, "0"));
const demoRows = [
  ["API service",2500,"allow","Approved terms matched"],
  ["API service",2500,"deny","Amount limit exceeded"],
  ["Usage subscription",1800,"required_human_approval","Human approval required"],
  ["Reference catalog",3200,"deny","Merchant not allowed"],
  ["Developer tools",1200,"allow","Approved terms matched"],
  ["Cloud services",4500,"deny","Approval revoked"]
].map(([merchant, amount, decision, reason], i) => ({
  id: demoIDs[i], intent_id: demoIDs[i], merchant, amount, decision, reason, currency: "usd",
  at: new Date(Date.UTC(2026, 10, 25, 14, 20 - i * 5)).toISOString()
}));
const fixture = {
  purchase_id: "demo-reconcile-001", as_of: "2026-11-25T14:45:00Z",
  approval: {max_total:3000,currency:"usd",single_use:true,expected_units:1,revoke_on_full_refund:true},
  provider: {charges:[{id:"fixture-charge",order_id:"fixture-order",currency:"usd",amount:2500}],state:"succeeded",refunded:0},
  ledger: {order_id:"fixture-order",currency:"usd",captured:2400,refunded:0,state:"succeeded",deadline:"2026-11-25T14:35:00Z"},
  delivery: {units:0,entitlement_active:false,deadline:"2026-11-25T14:40:00Z"}
};
const pages = {
  overview:["Overview","Payments overview","Monitor policy decisions, payment evidence, and verification results."],
  decisions:["Policy decisions","Policy decisions","Review authorization outcomes and open the trace for an intent."],
  trace:["Trace explorer","Trace explorer","Follow authorization, checkout, and local entitlement events."],
  reconciliation:["Reconciliation","Four-plane reconciliation","Compare approved terms, provider evidence, merchant postings, and delivery."],
  verification:["Verification","Verification","Run the bounded fulfillment model and inspect the exact failure schedule."]
};
const state = {
  rows: demoRows, token: "", scopeAvailable: false, report: null, reportCurrency: "usd", evidenceText: JSON.stringify(fixture, null, 2),
  filter:"all", search:"", intent:"", trace:[], traceError:"", traceBusy:false, run:null, mode:"control", runBusy:false, runError:"",
  purchase:"", collected:null, savedVerification:null,
  reconcileBusy:false, reconcileError:""
};
let workspaceRevision = 0;
let traceRevision = 0;

function escape(value) {
  return String(value ?? "").replace(/[&<>"']/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"})[c]);
}
function readable(value) {
  const text = String(value ?? "").replace(/[_.]/g," ").toLowerCase();
  return text.charAt(0).toUpperCase() + text.slice(1);
}
function reasonText(value) {
  return value === "OK" ? "Approved terms matched" : String(value ?? "").includes(" ") ? value : readable(value);
}
function money(amount, currency) {
  if (amount == null || !currency) return "—";
  try {
    const format = new Intl.NumberFormat(undefined,{style:"currency",currency:String(currency).toUpperCase()});
    return format.format(amount / Math.pow(10, format.resolvedOptions().maximumFractionDigits));
  } catch { return String(amount) + " minor units"; }
}
const when = value => value ? new Date(value).toLocaleString(undefined,{month:"short",day:"numeric",hour:"2-digit",minute:"2-digit"}) : "";
const short = value => value && value.length > 12 ? value.slice(0, 8) + "…" : value;
function badge(value) {
  const v = String(value).toLowerCase();
  const color = ["allow","matched","passed","reserved"].includes(v) ? "green" :
    ["deny","mismatch","failed"].includes(v) ? "red" : v === "modeled" ? "purple" : "amber";
  const name = {allow:"Allowed",deny:"Denied",required_human_approval:"Needs approval"}[v] || readable(v);
  return '<span class="pill '+color+'">'+escape(name)+'</span>';
}
const button = (label, action, glyph, primary = false) =>
  '<button type="button" class="button' + (primary ? ' primary' : '') + '" data-action="'+action+'">'+(glyph ? icon(glyph) : '')+escape(label)+'</button>';
const panel = (title, sub, content, tools = "") =>
  '<section class="panel"><div class="panel-heading"><div><h2>'+escape(title)+'</h2>'+(sub ? '<p>'+escape(sub)+'</p>' : '')+'</div>'+tools+'</div>'+content+'</section>';
const empty = (title, detail) => '<div class="empty"><strong>'+escape(title)+'</strong>'+escape(detail)+'</div>';
const currentPage = () => {
  const page = location.hash.slice(1).split("/")[0];
  return Object.hasOwn(pages,page) ? page : "overview";
};
function metric(label, count, hint, glyph, color = "") {
  return '<article class="metric"><span class="metric-heading">'+escape(label)+'<span class="metric-icon '+color+'">'+icon(glyph)+'</span></span><strong>'+escape(count)+'</strong><small>'+escape(hint)+'</small></article>';
}
function rowsMarkup(rows) {
  if (!rows.length) return empty("No matching decisions", "Try a different filter or connect a workspace with saved decisions.");
  return '<div class="table-scroll" tabindex="0"><table><thead><tr><th>Intent</th><th>Intent total</th><th>Decision</th><th>Reason</th><th class="td-right">Time</th></tr></thead><tbody>'+
    rows.map(d => '<tr><td><a class="row-link" title="'+escape(d.intent_id)+'" href="#trace/'+encodeURIComponent(d.intent_id)+'">'+escape(d.merchant)+'</a><small class="mono">'+escape(short(d.intent_id))+'</small></td><td class="amount">'+escape(money(d.amount,d.currency))+'</td><td>'+badge(d.decision)+'</td><td>'+escape(reasonText(d.reason))+'</td><td class="td-right">'+escape(when(d.at))+'</td></tr>').join("")+
    '</tbody></table></div>';
}
function overview() {
  const decisions = state.rows.length;
  const allowed = state.rows.filter(d => d.decision === "allow").length;
  const denied = state.rows.filter(d => d.decision === "deny").length;
  const findings = state.report?.Findings?.filter(f => f.Status === "MISMATCH") || [];
  const cards = '<div class="metrics">'+metric("Policy decisions",decisions,state.token ? "Latest 50 decisions" : "In this fixture","list")+
    metric("Allowed",allowed,"Approved terms matched","shield","green")+metric("Denied",denied,"Blocked by policy","blocked","red")+
    metric("Reconciliation mismatches",state.report ? findings.length : "—",state.report ? "Current evidence snapshot" : "Awaiting evidence","alert","amber")+'</div>';
  const activity = panel("Recent decisions",state.token ? "Recorded workspace activity" : "Simulated checkout policy cases", rowsMarkup(state.rows.slice(0,6)), '<a class="text-link" href="#decisions">View all '+icon("arrow")+'</a>');
  const exceptions = panel("Reconciliation",state.report ? "Purchase "+state.report.PurchaseID : "Evidence snapshot",
    state.report && findings.length ? '<div class="panel-body">'+findings.map(f => '<div class="finding"><div><strong>'+escape(f.Explanation)+'</strong><small>'+escape(f.RuleID)+'</small></div>'+badge(f.Status)+'</div>').join("")+'</div>' :
      empty(state.report ? "No mismatches detected" : "No evidence evaluated", state.report ? "Review all rule outcomes for pending or unsupported findings." : "Run reconciliation with a four-plane snapshot."),
    '<a class="text-link" href="#reconciliation" aria-label="Open reconciliation">'+icon("arrow")+'</a>');
  const verify = panel("Verification","Deterministic fulfillment model",'<div class="panel-body health-list"><div class="health-line">'+icon("pulse")+'<p>Seed 42 · bounded schedules</p>'+badge("Modeled")+'</div><a class="text-link" href="#verification">Open failure explorer '+icon("arrow")+'</a></div>');
  return cards+'<div class="overview-grid">'+activity+'<div class="stack">'+exceptions+verify+'</div></div>';
}
function decisionsPage() {
  const filters = '<div class="toolbar"><label for="decision-search">Search</label><input id="decision-search" type="search" value="'+escape(state.search)+'" placeholder="Search merchant, intent, or reason"><label for="decision-filter">Decision</label><select id="decision-filter">'+
    [["all","All decisions"],["allow","Allowed"],["deny","Denied"],["required_human_approval","Needs approval"]].map(([v,l]) => '<option value="'+v+'"'+(state.filter === v ? " selected":"")+'>'+l+'</option>').join("")+'</select></div>';
  return panel("Authorization decisions",state.token ? "Latest 50 decisions visible to your role" : "Simulated policy decisions",filters+'<div id="filtered-rows">'+filteredRows()+'</div>');
}
function filteredRows() {
  const q = state.search.trim().toLowerCase();
  return rowsMarkup(state.rows.filter(d => (state.filter === "all" || d.decision === state.filter) &&
    [d.merchant, d.intent_id, reasonText(d.reason)].some(v => String(v).toLowerCase().includes(q))));
}
function sampleTrace(id) {
  const row = demoRows.find(d => d.intent_id === id);
  if (!row) return [];
  const at = delta => new Date(Date.parse(row.at) + delta * 60_000).toISOString();
  const events = [{at:at(-8),kind:"session.created",detail:"Controller session started"},
    {at:at(-5),kind:"intent.priced",detail:row.merchant}];
  if (row.decision !== "required_human_approval") events.push({at:at(-2),kind:"approval.granted",detail:"Reviewed intent terms"});
  events.push({at:at(0),kind:"decision."+row.decision,detail:reasonText(row.reason)});
  if (row.decision === "allow") events.push(
    {at:at(1),kind:"checkout.creation_claimed",detail:"Simulated durable request"},
    {at:at(2),kind:"dispatch.confirm.provider_confirmed",detail:"Simulated adapter response"},
    {at:at(3),kind:"capture.recorded",detail:"Simulated verified capture"},
    {at:at(4),kind:"entitlement.granted",detail:"Simulated merchant entitlement"});
  return events.reverse();
}
function timeline(events) {
  return '<ol class="timeline">'+events.map(e => '<li><div class="event-row"><h3>'+escape(readable(e.kind))+'</h3><time datetime="'+escape(e.at)+'">'+escape(when(e.at))+'</time></div>'+(e.detail ? '<p>'+escape(e.detail)+'</p>' : '')+'</li>').join("")+'</ol>';
}
function tracePage() {
  const controls = '<form class="toolbar" id="trace-form"><label for="intent-id">Intent ID</label><input id="intent-id" required placeholder="'+(state.token ? 'Intent UUID' : 'demo-001')+'" value="'+escape(state.intent)+'"><button class="button primary">Load trace</button></form>';
  const content = state.traceBusy ? '<p class="empty">Loading trace…</p>' : state.traceError ?
    empty("Trace unavailable",state.traceError) : state.trace.length ? timeline(state.trace) : empty("Choose an intent","Open a recent decision or enter the intent ID.");
  const links = state.rows.slice(0,6).map(d => '<a href="#trace/'+encodeURIComponent(d.intent_id)+'"><span>'+escape(d.merchant)+' <small class="mono">'+escape(short(d.intent_id))+'</small></span>'+icon("chevron")+'</a>').join("");
  const purchase=state.rows.find(row=>row.intent_id===state.intent && row.purchase_id)?.purchase_id;
  const collect=purchase ? '<a class="button" href="#reconciliation/'+encodeURIComponent(purchase)+'">Reconcile purchase</a>' : '';
  return '<div class="overview-grid">'+panel("Intent timeline",state.token ? "Scoped authorization, checkout, and entitlement events" : "Simulated lifecycle events",controls+content,collect)+panel("Recent intents","From the decision feed",links?'<div class="panel-body trace-links">'+links+'</div>':empty("No recent intents","Paste an intent ID to look it up."))+'</div>';
}
function reconciliation() {
  const r = state.report;
  const metrics = r ? '<div class="metrics">'+metric("Authorized",money(r.Authorized,state.reportCurrency),"Approval evidence","shield")+metric("Confirmed",money(r.Confirmed,state.reportCurrency),"Provider evidence","check","green")+metric("Ledgered",money(r.Ledgered,state.reportCurrency),"Merchant ledger","balance","amber")+metric("Delivered",r.Delivered,"Delivery units","workspace")+'</div>' : "";
  const findings = r ? '<div class="table-scroll" tabindex="0"><table><thead><tr><th>Rule</th><th>Finding</th><th>Outcome</th></tr></thead><tbody>'+
    r.Findings.map(f => '<tr><td class="mono">'+escape(f.RuleID)+'</td><td>'+escape(f.Explanation)+'</td><td>'+badge(f.Status)+'</td></tr>').join("")+'</tbody></table></div>' : empty("No report yet","Evaluate an evidence snapshot to see its findings.");
  const form = '<form id="reconcile-form" class="panel-body field-group"><label class="upload" for="evidence-file">Open a JSON snapshot</label><input id="evidence-file" type="file" accept=".json,application/json"><div class="field"><label for="evidence">Evidence JSON</label><textarea id="evidence" spellcheck="false" required></textarea></div>'+
    (state.reconcileError ? '<p class="message-error" role="alert">'+escape(state.reconcileError)+'</p>' : '')+
    '<div class="actions"><button class="button primary" '+(state.reconcileBusy ? 'disabled':'')+'>'+(state.reconcileBusy?'Evaluating…':'Evaluate snapshot')+'</button>'+button("Load demo snapshot","load-fixture")+'</div></form>';
  const collect=state.token ? panel("Workspace purchase","Collect recorded approval, provider, ledger, and destination evidence.",
    '<form id="collect-form" class="panel-body toolbar"><label for="purchase-id">Purchase UUID</label><input id="purchase-id" required value="'+escape(state.purchase)+'">'+
    '<button class="button primary" '+(state.reconcileBusy?'disabled':'')+'>Collect evidence</button></form>') : '';
  return metrics+'<div class="overview-grid">'+panel("Rule outcomes",state.collected ? "Saved run · "+state.collected.id : r ? "Snapshot · "+r.PurchaseID : "Supplied evidence",findings)+panel("Evidence snapshot","Evaluate supplied evidence from the four planes.",form)+'</div>'+collect;
}
function verification() {
  const modes = '<div class="toggle">'+[["control","Control"],["fault","Lost receipt"],["race-control","Race control"],["race","Duplicate receipt"]]
    .map(([mode,label])=>'<button data-action="mode-'+mode+'" aria-pressed="'+(state.mode===mode)+'">'+label+'</button>').join("")+'</div>';
  const r = state.run;
  const summary = r ? '<div class="metrics">'+metric("Schedules",r.schedules,"Seed "+r.seed,"pulse")+metric("Violations",r.failures,"Modeled schedules","alert","amber")+metric("Replay steps",r.schedule.length,"Selected schedule","trace")+metric("Reduced witness",r.witness?.Steps.length ?? "—",r.witness ? r.witness.Violation.InvariantID : "No failing witness","list")+'</div>' : "";
  const steps = list => '<ol class="timeline">'+list.map(t => '<li><div class="event-row"><h3>'+escape(readable(t.Step.ID))+'</h3>'+badge(t.Step.Fault==="none"?"modeled":t.Step.Fault)+'</div><p>'+escape(t.Before.Payment)+' → '+escape(t.After.Payment)+' · receipts '+escape(t.Before.Receipts)+' → '+escape(t.After.Receipts)+'</p></li>').join("")+'</ol>';
  const regression = r?.regression ? panel("Generated Go regression","Replays the minimized witness on the fixed model.",
    '<pre class="source"><code>'+escape(r.regression)+'</code></pre>',button("Download Go test","export-test","download")) : "";
  return panel("Run verification",state.savedVerification ? "Saved local model run · "+state.savedVerification.id : "Local model · no provider calls",'<div class="panel-body actions">'+modes+button(state.runBusy?"Running…":"Run model","run","pulse",true)+(r ? button("Export result","export-run","download") : "")+'</div>'+
    (state.runError ? '<p class="panel-body message-error" role="alert">'+escape(state.runError)+'</p>' : ""))+
    '<div class="verification-results">'+summary+(r ? '<div class="overview-grid">'+panel("Selected schedule","Exact modeled transition order",steps(r.schedule))+
      panel(r.witness?"Minimized witness":"Verification result",r.witness?r.witness.Violation.InvariantID+" · "+r.witness.OriginalSteps+" → "+r.witness.Steps.length+" steps":"Control schedule",r.witness?steps(r.witness.Transitions):empty("No violation found","The model passed for the explored schedules."))+'</div>' : "")+regression+'</div>';
}
function render() {
  const page = currentPage();
  const [label,title,description] = pages[page];
  document.querySelector("#breadcrumb").textContent = label;
  document.querySelector("#title").textContent = title;
  document.querySelector("#description").textContent = description;
  document.title = label+" · PayProof";
  document.querySelectorAll("nav [data-page]").forEach(link => {
    if (link.dataset.page === page) link.setAttribute("aria-current","page"); else link.removeAttribute("aria-current");
  });
  actions.innerHTML = page === "overview" ? '<a class="button primary" href="#verification">'+icon("pulse")+'Run verification</a>' :
    page === "reconciliation" && state.report ? button("Export findings","export-report","download") : "";
  view.innerHTML = {overview,decisions:decisionsPage,trace:tracePage,reconciliation,verification}[page]();
  view.setAttribute("aria-busy","false");
  if (page === "reconciliation") document.querySelector("#evidence").value = state.evidenceText;
  if (page === "verification") view.querySelector('[data-action="run"]').disabled = state.runBusy;
}
function notification(message = "", error = false) {
  status.textContent = message;
  status.hidden = !message;
  status.classList.toggle("error",error);
}
async function request(path, {token = "", body, key} = {}) {
  const headers = {Accept:"application/json"};
  if (token) headers.Authorization = "Bearer "+token;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (key) headers["X-Idempotency-Key"] = key;
  const response = await fetch(path,{method:body === undefined ? "GET" : "POST", headers, body, cache:"no-store"});
  if (!response.ok) {
    if (response.status === 401) throw new Error("The token is invalid or disabled.");
    if (response.status === 404) throw new Error("This intent is unavailable in the current workspace.");
    if (response.status === 400 || response.status === 422) throw new Error("Check the snapshot fields and use valid evidence JSON.");
    throw new Error("PayProof could not complete the request.");
  }
  return response.json();
}
async function loadTrace(id) {
  state.intent = id;
  state.trace = [];
  state.traceError = "";
  const sequence = ++traceRevision;
  state.traceBusy = !!state.token && !!id;
  if (!state.token && id) {
    state.trace = sampleTrace(id);
    if (!state.trace.length) state.traceError = "Choose a demo intent such as demo-001.";
  }
  render();
  if (!state.traceBusy) return;
  try {
    const result = await request("/v1/dashboard/intents/"+encodeURIComponent(id)+"/timeline",{token:state.token});
    if (sequence === traceRevision) state.trace = result.events;
  } catch (err) {
    if (sequence === traceRevision) state.traceError = err.message;
  } finally {
    if (sequence === traceRevision) { state.traceBusy = false; if (currentPage()==="trace") render(); }
  }
}
function route() {
  notification();
  if (currentPage() === "trace") {
    const id = location.hash.slice(7);
    try { void loadTrace(decodeURIComponent(id)); } catch { void loadTrace(""); }
  } else {
    if (currentPage()==="reconciliation" && location.hash.includes("/")) state.purchase=location.hash.split("/")[1];
    render();
  }
}
function setWorkspace(token, rows) {
  workspaceRevision++;
  state.token=token;
  state.rows=rows;
  state.report=null;
  state.collected=null;
  state.purchase="";
  state.run=null;
  state.savedVerification=null;
  state.runBusy=false;
  state.reconcileBusy=false;
  state.reconcileError="";
  state.evidenceText=token ? "" : JSON.stringify(fixture,null,2);
  state.filter="all";
  state.search="";
  document.querySelector("#workspace-name").textContent=token?"Connected workspace":"Demo workspace";
  document.querySelector("#workspace-description").textContent=token?"Scoped read access":"Local fixture data";
  const env=document.querySelector("#environment");
  env.replaceChildren(document.createElement("i"),document.createTextNode(token?"Workspace data":"Demo mode"));
  env.classList.toggle("live",!!token);
  dialog.close();
  if (location.hash === "#overview") route(); else location.hash="#overview";
  if (!token) void evaluate(state.evidenceText);
}
async function evaluate(input) {
  if (state.reconcileBusy) return;
  state.evidenceText=input;
  state.reconcileError="";
  let data;
  try { data=JSON.parse(input); } catch { state.reconcileError="Enter valid JSON."; render(); return; }
  const revision=workspaceRevision;
  state.reconcileBusy=true;
  render();
  try {
    const report=await request("/v1/reconcile",{body:input});
    if (revision !== workspaceRevision) return;
    state.report=report;
    state.collected=null;
    state.reportCurrency=data.approval?.currency ?? data.ledger?.currency ?? "";
  } catch (err) {
    if (revision === workspaceRevision) state.reconcileError=err.message;
  } finally {
    if (revision === workspaceRevision) { state.reconcileBusy=false; if (["overview","reconciliation"].includes(currentPage())) render(); }
  }
}
async function collectPurchase(purchase) {
  if (!state.token || state.reconcileBusy) return;
  const revision=workspaceRevision;
  state.purchase=purchase;
  state.reconcileBusy=true;
  state.reconcileError="";
  render();
  try {
    const result=await request("/v1/reconciliations",{token:state.token,key:crypto.randomUUID(),body:JSON.stringify({purchase_id:purchase})});
    if (revision!==workspaceRevision) return;
    state.collected=result;
    state.report=result.report;
    state.reportCurrency=result.currency;
  } catch (err) {
    if (revision===workspaceRevision) state.reconcileError=err.message;
  } finally {
    if (revision===workspaceRevision) {
      state.reconcileBusy=false;
      if (currentPage()==="reconciliation") render();
    }
  }
}
function download(name, data, type = "application/json") {
  const href=URL.createObjectURL(new Blob([type === "application/json" ? JSON.stringify(data,null,2) : data],{type}));
  const link=document.createElement("a");
  link.href=href; link.download=name; link.click();
  setTimeout(()=>URL.revokeObjectURL(href),1000);
}
document.querySelector("#workspace").addEventListener("click", () => {
  connectError.hidden=true;
  document.querySelector("#token").value="";
  dialog.showModal();
});
document.querySelector("#close-connect").addEventListener("click",()=>dialog.close());
document.querySelector("#use-demo").addEventListener("click",()=>setWorkspace("",demoRows));
document.querySelector("#connect-form").addEventListener("submit",async event => {
  event.preventDefault();
  connectError.hidden=true;
  if (!state.scopeAvailable) {
    connectError.textContent="Start the API with INTENTGUARD_AGENTTRUST_DB_DSN to connect a workspace.";
    connectError.hidden=false;
    return;
  }
  const submit=document.querySelector("#connect-submit");
  const field=document.querySelector("#token");
  const token=field.value.trim();
  submit.disabled=true;
  try {
    const result=await request("/v1/dashboard/decisions",{token});
    field.value="";
    if (dialog.open) setWorkspace(token,result.decisions);
  } catch(err) { connectError.textContent=err.message; connectError.hidden=false; }
  finally { submit.disabled=false; }
});
document.querySelector("#refresh").addEventListener("click",async event => {
  const refresh=event.currentTarget;
  const revision=workspaceRevision;
  refresh.disabled=true;
  try {
    if (state.token) {
      const result=await request("/v1/dashboard/decisions",{token:state.token});
      if (revision !== workspaceRevision) return;
      state.rows=result.decisions;
    }
    if (currentPage()==="trace") await loadTrace(state.intent); else render();
    notification("Workspace refreshed.");
  } catch(err) { if (revision === workspaceRevision) notification(err.message,true); }
  finally { refresh.disabled=false; }
});
document.addEventListener("input",event=>{
  if (event.target.id==="decision-search") {
    state.search=event.target.value;
    document.querySelector("#filtered-rows").innerHTML=filteredRows();
  }
  if (event.target.id==="evidence") state.evidenceText=event.target.value;
});
document.addEventListener("change",async event=>{
  if (event.target.id==="decision-filter") {
    state.filter=event.target.value;
    document.querySelector("#filtered-rows").innerHTML=filteredRows();
  }
  if (event.target.id==="evidence-file") {
    const file=event.target.files[0];
    if (!file) return;
    const revision=workspaceRevision;
    if (file.size > 1048576) { state.reconcileError="Choose a JSON snapshot smaller than 1 MiB."; render(); return; }
    try {
      const input=await file.text();
      if (revision!==workspaceRevision || currentPage()!=="reconciliation") return;
      state.evidenceText=input;
      state.reconcileError="";
      render();
    } catch {
      if (revision===workspaceRevision && currentPage()==="reconciliation") {
        state.reconcileError="Could not read this file.";
        render();
      }
    }
  }
});
document.addEventListener("submit",event=>{
  if (event.target.id==="trace-form") {
    event.preventDefault();
    const hash="#trace/"+encodeURIComponent(document.querySelector("#intent-id").value.trim());
    if (location.hash===hash) route(); else location.hash=hash;
  }
  if (event.target.id==="reconcile-form") {
    event.preventDefault();
    void evaluate(document.querySelector("#evidence").value);
  }
  if (event.target.id==="collect-form") {
    event.preventDefault();
    void collectPurchase(document.querySelector("#purchase-id").value.trim());
  }
});
document.addEventListener("click",async event=>{
  const action=event.target.closest("[data-action]")?.dataset.action;
  if (action==="export-report" && state.report) download("payproof-reconciliation.json",state.collected ?? state.report);
  if (action==="export-run" && state.run) download("payproof-verification.json",state.savedVerification ?? state.run);
  if (action==="export-test" && state.run?.regression) download("fulfillment_regression_test.go",state.run.regression,"text/plain");
  if (action==="load-fixture") {
    state.evidenceText=JSON.stringify(fixture,null,2);
    state.reconcileError="";
    render();
  }
  if (action?.startsWith("mode-")) {
    if (state.runBusy) return;
    state.mode=action.slice(5);
    state.run=null;
    state.savedVerification=null;
    state.runError="";
    render();
  }
  if (action==="run" && !state.runBusy) {
    state.runBusy=true;
    state.runError="";
    render();
    const revision=workspaceRevision;
    try {
      if (state.token) {
        const saved=await request("/v1/verification-runs",{token:state.token,key:crypto.randomUUID(),body:JSON.stringify({scenario:state.mode,seed:42,max_schedules:500})});
        if (revision!==workspaceRevision) return;
        state.savedVerification=saved;
        state.run=saved.result;
      } else {
        const result=await request("/v1/dashboard/verification?mode="+state.mode);
        if (revision===workspaceRevision) state.run=result;
      }
    }
    catch (err) { if (revision===workspaceRevision) state.runError=err.message; }
    finally { if (revision===workspaceRevision) { state.runBusy=false; if (currentPage()==="verification") render(); } }
  }
});
window.addEventListener("hashchange",route);
route();
void request("/v1/dashboard/capabilities").then(value=>{state.scopeAvailable=value.workspace;}).catch(()=>{});
void evaluate(state.evidenceText);
