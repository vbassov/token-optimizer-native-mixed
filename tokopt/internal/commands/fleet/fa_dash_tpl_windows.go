//go:build windows

package fleet

// fa_dash_tpl_windows.go: the page fleet.py _generate_dashboard_html returns,
// with the f-string's doubled braces undone and each {expression} replaced by
// an @@MARKER@@ that faDashboardHTML fills in one strings.Replacer pass (the
// filled-in values are never rescanned). Kept in a .go file so a change here
// changes the binary's source digest.

const faDashTpl = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Fleet Auditor</title>
<link rel="preconnect" href="https://fonts.googleapis.com">
<link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>
<link href="https://fonts.googleapis.com/css2?family=JetBrains+Mono:wght@300;500&family=Space+Grotesk:wght@300;400;500;600;700&display=swap" rel="stylesheet">
<style>
*, *::before, *::after { box-sizing: border-box; margin: 0; padding: 0; outline: none; }
:root {
  --c-bg: #0a0b10;
  --c-surface: #13151a;
  --c-surface-hover: #1c1f26;
  --c-accent-cyan: #00f0ff;
  --c-accent-blue: #0066ff;
  --c-accent-glow: rgba(0, 240, 255, 0.4);
  --c-text-main: #ffffff;
  --c-text-dim: #7d8ca3;
  --c-border: rgba(255, 255, 255, 0.08);
  --c-success: #22c55e;
  --c-warning: #f59e0b;
  --c-danger: #ef4444;
  --font-sans: 'Space Grotesk', sans-serif;
  --font-mono: 'JetBrains Mono', monospace;
  --s-1: 4px; --s-2: 8px; --s-3: 16px; --s-4: 24px; --s-5: 32px; --s-6: 64px;
  --glow-sm: 0 0 10px var(--c-accent-glow);
  --glow-text: 0 0 8px rgba(0, 240, 255, 0.6);
}
body {
  background-color: var(--c-bg);
  color: var(--c-text-main);
  font-family: var(--font-sans);
  font-weight: 300;
  font-size: 18px;
  line-height: 1.5;
  min-height: 100vh;
  overflow-x: hidden;
  -webkit-font-smoothing: antialiased;
  background-image: radial-gradient(circle at 50% 0%, #1a253a 0%, var(--c-bg) 60%);
}
body::before {
  content: "";
  position: fixed;
  top: 0; left: 0; width: 100%; height: 100%;
  background-image:
    linear-gradient(rgba(255,255,255,0.03) 1px, transparent 1px),
    linear-gradient(90deg, rgba(255,255,255,0.03) 1px, transparent 1px);
  background-size: 40px 40px;
  pointer-events: none;
  z-index: 0;
}
h1, h2, h3, h4 { font-weight: 400; }
::-webkit-scrollbar { width: 6px; }
::-webkit-scrollbar-track { background: var(--c-bg); }
::-webkit-scrollbar-thumb { background: #333; border-radius: 3px; }
::-webkit-scrollbar-thumb:hover { background: #555; }

.layout {
  display: grid;
  grid-template-columns: 260px 1fr 340px;
  height: 100vh;
  width: 100vw;
  max-width: 1800px;
  margin: 0 auto;
  position: relative;
  z-index: 1;
}

/* NAV */
.nav-col {
  padding: var(--s-4);
  border-right: 1px solid var(--c-border);
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  background: linear-gradient(90deg, transparent, rgba(0,0,0,0.2));
  backdrop-filter: blur(10px);
}
.brand {
  font-family: var(--font-sans);
  font-weight: 700;
  font-size: 24px;
  margin-bottom: var(--s-5);
  display: flex;
  align-items: center;
  gap: var(--s-2);
  color: var(--c-text-main);
  letter-spacing: -0.02em;
}
.brand span {
  width: 12px; height: 12px;
  background: var(--c-accent-cyan);
  border-radius: 2px;
  display: inline-block;
  box-shadow: var(--glow-sm);
}
.nav-menu { display: flex; flex-direction: column; gap: 2px; }
.nav-item {
  padding: 12px var(--s-2);
  cursor: pointer;
  opacity: 0.6;
  transition: all 0.3s cubic-bezier(0.2, 0.8, 0.2, 1);
  text-decoration: none;
  color: var(--c-text-main);
  display: flex;
  justify-content: space-between;
  align-items: center;
  font-family: var(--font-sans);
  text-transform: uppercase;
  letter-spacing: 0.1em;
  font-size: 15px;
  border-left: 2px solid transparent;
}
.nav-item:hover, .nav-item.active {
  opacity: 1;
  background: linear-gradient(90deg, rgba(0,240,255,0.05), transparent);
  border-left-color: var(--c-accent-cyan);
  text-shadow: var(--glow-text);
}
.nav-item.active { font-weight: 600; }
.nav-badge {
  font-family: var(--font-mono);
  font-size: 13px;
  color: var(--c-accent-cyan);
  border: 1px solid var(--c-accent-cyan);
  padding: 0 4px;
  border-radius: 2px;
  text-shadow: 0 0 5px var(--c-accent-cyan);
}
.nav-separator {
  height: 1px;
  background: var(--c-border);
  margin: var(--s-2) 0;
}
.nav-back {
  opacity: 0.4;
  font-size: 13px;
  margin-top: var(--s-3);
  border-left: 2px solid transparent;
}
.nav-back:hover { opacity: 0.8; border-left-color: var(--c-text-dim); }
.user-profile {
  font-size: 15px;
  color: var(--c-text-dim);
  border-top: 1px solid var(--c-border);
  padding-top: var(--s-3);
  font-family: var(--font-mono);
}
.user-profile i { font-style: italic; color: var(--c-accent-cyan); }

/* MAIN */
.main-col {
  padding: var(--s-5);
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: var(--s-5);
}
.view { display: none; }
.view.active { display: flex; flex-direction: column; gap: var(--s-5); }
.section-header { margin-bottom: var(--s-2); }
.label {
  font-size: 14px;
  text-transform: uppercase;
  letter-spacing: 0.15em;
  color: var(--c-text-dim);
  font-family: var(--font-mono);
  font-weight: 500;
}
.section-header h1 {
  font-family: var(--font-sans);
  font-weight: 300;
  font-size: 48px;
  margin: var(--s-2) 0;
  line-height: 1;
  letter-spacing: -0.02em;
  background: linear-gradient(180deg, #fff, #aaa);
  -webkit-background-clip: text;
  -webkit-text-fill-color: transparent;
}
.section-header p {
  font-size: 12px;
  color: var(--c-text-dim);
  max-width: 460px;
  line-height: 1.6;
  font-family: var(--font-mono);
}

/* CARDS */
.card {
  background: var(--c-surface);
  border: 1px solid var(--c-border);
  border-radius: 12px;
  padding: var(--s-4);
  transition: border-color 0.3s;
}
.card:hover { border-color: rgba(255,255,255,0.15); }
.card-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: var(--s-3);
  font-size: 15px;
}
.card-header span:first-child { font-weight: 500; }
.dashboard-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(280px, 1fr));
  gap: var(--s-3);
}
.metric-large {
  font-family: var(--font-mono);
  font-size: 36px;
  font-weight: 500;
  color: var(--c-accent-cyan);
  text-shadow: var(--glow-text);
  margin-bottom: var(--s-1);
}
.metric-sub {
  font-size: 13px;
  color: var(--c-text-dim);
  font-family: var(--font-mono);
}
.mini-stats {
  display: flex;
  gap: var(--s-4);
  margin-top: var(--s-3);
  padding-top: var(--s-3);
  border-top: 1px solid var(--c-border);
}
.mini-stat-item { display: flex; flex-direction: column; }
.mini-val {
  font-family: var(--font-mono);
  font-size: 16px;
  color: var(--c-text-main);
}
.mini-label {
  font-size: 11px;
  text-transform: uppercase;
  letter-spacing: 0.1em;
  color: var(--c-text-dim);
}

/* HERO STATS */
.stat-row {
  display: grid;
  grid-template-columns: repeat(4, 1fr);
  gap: var(--s-3);
  margin-bottom: var(--s-4);
}
.stat-card {
  background: var(--c-surface);
  border: 1px solid var(--c-border);
  border-radius: 12px;
  padding: var(--s-4);
  text-align: center;
}
.stat-card-value {
  font-family: var(--font-mono);
  font-size: 32px;
  font-weight: 500;
  color: var(--c-accent-cyan);
  text-shadow: var(--glow-text);
}
.stat-card-label {
  font-size: 11px;
  text-transform: uppercase;
  letter-spacing: 0.15em;
  color: var(--c-text-dim);
  margin-top: var(--s-1);
}

/* WASTE */
.waste-card {
  background: var(--c-surface);
  border: 1px solid var(--c-border);
  border-radius: 12px;
  padding: var(--s-4);
  margin-bottom: var(--s-3);
  border-left: 3px solid var(--c-text-dim);
  transition: border-color 0.3s;
}
.waste-card.critical { border-left-color: var(--c-danger); }
.waste-card.high { border-left-color: var(--c-warning); }
.waste-card.medium { border-left-color: var(--c-accent-cyan); }
.waste-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: var(--s-2);
}
.waste-severity {
  font-size: 11px;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.1em;
  padding: 2px 8px;
  border-radius: 3px;
  margin-right: var(--s-2);
}
.waste-severity.critical { background: rgba(239,68,68,0.2); color: var(--c-danger); }
.waste-severity.high { background: rgba(245,158,11,0.2); color: var(--c-warning); }
.waste-severity.medium { background: rgba(0,240,255,0.1); color: var(--c-accent-cyan); }
.waste-severity.low { background: rgba(125,140,163,0.1); color: var(--c-text-dim); }
.waste-system { font-size: 13px; color: var(--c-text-dim); }
.waste-desc { font-size: 16px; margin-bottom: var(--s-2); }
.waste-rec { font-size: 14px; color: var(--c-text-dim); margin-bottom: var(--s-2); }
.waste-savings {
  font-family: var(--font-mono);
  font-size: 16px;
  color: var(--c-success);
  text-shadow: 0 0 6px rgba(34,197,94,0.4);
}
.waste-fix {
  margin-top: var(--s-2);
  padding: var(--s-2) var(--s-3);
  background: rgba(0,0,0,0.3);
  border-radius: 6px;
  font-family: var(--font-mono);
  font-size: 13px;
  color: var(--c-text-dim);
  white-space: pre-wrap;
  line-height: 1.6;
}

/* CHART (daily cost bars) */
.chart-container { padding: var(--s-2) 0; }
.bar-chart {
  display: flex;
  align-items: flex-end;
  gap: 2px;
  height: 120px;
  padding-top: var(--s-2);
}
.bar {
  flex: 1;
  background: var(--c-accent-cyan);
  border-radius: 2px 2px 0 0;
  min-width: 4px;
  opacity: 0.7;
  transition: opacity 0.2s;
  position: relative;
}
.bar:hover { opacity: 1; }
.bar-label {
  display: flex;
  justify-content: space-between;
  font-size: 11px;
  color: var(--c-text-dim);
  font-family: var(--font-mono);
  margin-top: var(--s-1);
}

/* PROJECTS */
.proj-row {
  display: flex;
  align-items: center;
  gap: var(--s-3);
  padding: var(--s-2) 0;
  border-bottom: 1px solid var(--c-border);
  font-size: 14px;
}
.proj-row:last-child { border-bottom: none; }
.proj-name { flex: 1; font-weight: 400; }
.proj-stat { color: var(--c-text-dim); font-family: var(--font-mono); font-size: 13px; min-width: 80px; text-align: right; }
.proj-cost { font-family: var(--font-mono); font-size: 13px; color: var(--c-accent-cyan); min-width: 70px; text-align: right; }

/* MODEL BAR */
.model-bar {
  display: flex;
  height: 24px;
  border-radius: 6px;
  overflow: hidden;
  margin-bottom: var(--s-2);
}
.model-segment { transition: width 0.5s; }
.model-segment.fable { background: #e11d48; }
.model-segment.opus { background: #a855f7; }
.model-segment.sonnet { background: #3b82f6; }
.model-segment.haiku { background: #22c55e; }
.model-segment.other { background: #6b7280; }
.model-legend {
  display: flex;
  gap: var(--s-3);
  flex-wrap: wrap;
  font-size: 12px;
  font-family: var(--font-mono);
  color: var(--c-text-dim);
}
.model-legend-item { display: flex; align-items: center; gap: 6px; }
.model-legend-dot { width: 8px; height: 8px; border-radius: 2px; }
.model-legend-dot.fable { background: #e11d48; }
.model-legend-dot.opus { background: #a855f7; }
.model-legend-dot.sonnet { background: #3b82f6; }
.model-legend-dot.haiku { background: #22c55e; }
.model-legend-dot.other { background: #6b7280; }

/* RIGHT PANEL */
.config-col {
  border-left: 1px solid var(--c-border);
  padding: var(--s-4);
  background: rgba(10,11,16,0.8);
  display: flex;
  flex-direction: column;
  gap: var(--s-4);
  overflow-y: auto;
}
.section-title {
  font-size: 14px;
  text-transform: uppercase;
  letter-spacing: 0.2em;
  margin-bottom: var(--s-3);
  color: var(--c-text-dim);
  padding-bottom: var(--s-1);
  border-bottom: 1px solid var(--c-border);
  font-family: var(--font-mono);
}
.summary-metric {
  font-family: var(--font-mono);
  font-size: 18px;
  color: var(--c-text-dim);
  margin-bottom: var(--s-3);
}
.summary-metric .num {
  color: var(--c-accent-cyan);
  text-shadow: var(--glow-text);
}
.version-footer {
  margin-top: auto;
  padding-top: var(--s-4);
  border-top: 1px solid var(--c-border);
  font-size: 13px;
  color: var(--c-text-dim);
  display: flex;
  justify-content: space-between;
  align-items: center;
}
.version-footer a { color: var(--c-accent-cyan); text-decoration: none; }
.social-icons { display: flex; gap: var(--s-2); }
.social-link { color: var(--c-text-dim); transition: color 0.2s; }
.social-link:hover { color: var(--c-accent-cyan); }

.empty-state {
  text-align: center;
  padding: var(--s-6) var(--s-4);
  color: var(--c-text-dim);
  font-family: var(--font-mono);
  font-size: 14px;
}

@media (max-width: 1100px) {
  .layout { grid-template-columns: 1fr; height: auto; }
  .nav-col { display: none; }
  .config-col { display: none; }
  .stat-row { grid-template-columns: repeat(2, 1fr); }
}
.unpriced-banner {
  background: rgba(245, 158, 11, 0.08);
  border: 1px solid var(--c-warning);
  border-radius: 8px;
  padding: var(--s-3);
  margin-bottom: var(--s-4);
  font-size: 15px;
  color: var(--c-text-main);
  line-height: 1.6;
}
.unpriced-banner code {
  font-family: var(--font-mono);
  font-size: 13px;
  color: var(--c-warning);
  word-break: break-all;
}
</style>
</head>
<body>

<div class="layout">
  <!-- NAV -->
  <nav class="nav-col">
    <div>
      <div class="brand"><span></span> Fleet Auditor</div>
      <div class="nav-menu">
        <a class="nav-item active" data-view="overview">Overview</a>
        <a class="nav-item" data-view="waste">Waste <span class="nav-badge">@@WASTE_COUNT@@</span></a>
        <a class="nav-item" data-view="systems">Systems</a>
        <a class="nav-item" data-view="daily">Daily</a>
        <div class="nav-separator"></div>
        @@BACK_LINK@@
      </div>
    </div>
    <div class="user-profile">generated: <i>@@GENERATED@@</i></div>
  </nav>

  <!-- MAIN -->
  <main class="main-col">
    <!-- Overview -->
    <div class="view active" id="view-overview">
      <div class="section-header">
        <div class="label">Fleet Token Audit</div>
        <h1>Overview</h1>
        <p>Cross-platform agent token usage and waste detection.</p>
      </div>
@@UNPRICED_BANNER@@
      <div class="stat-row">
        <div class="stat-card">
          <div class="stat-card-value">@@TOTAL_RUNS@@</div>
          <div class="stat-card-label">Total Runs</div>
        </div>
        <div class="stat-card">
          <div class="stat-card-value">@@TOTAL_COST@@@@COST_ASTERISK@@</div>
          <div class="stat-card-label">Total Cost@@COST_UNDERSTATED@@</div>
        </div>
        <div class="stat-card">
          <div class="stat-card-value">@@SYSTEM_COUNT@@</div>
          <div class="stat-card-label">Systems</div>
        </div>
        <div class="stat-card">
          <div class="stat-card-value" style="color: var(--c-success)">@@TOTAL_WASTE@@/mo</div>
          <div class="stat-card-label">Potential Savings</div>
        </div>
      </div>

      <div class="dashboard-grid">
        @@SYS_OVERVIEW@@
      </div>
    </div>

    <!-- Waste -->
    <div class="view" id="view-waste">
      <div class="section-header">
        <div class="label">Waste Detection</div>
        <h1>Findings</h1>
        <p>Identified waste patterns with dollar savings estimates and fix snippets.</p>
      </div>
      @@WASTE_HTML@@
    </div>

    <!-- Systems -->
    <div class="view" id="view-systems">
      <div class="section-header">
        <div class="label">System Breakdown</div>
        <h1>Systems</h1>
        <p>Per-system usage, model mix, and top projects.</p>
      </div>
      <div class="dashboard-grid">
        @@SYS_SYSTEMS@@
      </div>
      <div class="card" id="model-mix-card" style="margin-top: var(--s-3);">
        <div class="card-header"><span>Model Mix</span><span class="label">Cost distribution by model</span></div>
        <div id="model-mix-content"></div>
      </div>
      <div class="card" style="margin-top: var(--s-3);">
        <div class="card-header"><span>Top Projects</span><span class="label">By total cost</span></div>
        @@PROJ_HTML@@
      </div>
    </div>

    <!-- Daily -->
    <div class="view" id="view-daily">
      <div class="section-header">
        <div class="label">Time Series</div>
        <h1>Daily</h1>
        <p>Daily cost and run count over the scan window.</p>
      </div>
      <div class="card">
        <div class="card-header"><span>Daily Cost</span></div>
        <div class="chart-container">
          <div class="bar-chart" id="daily-chart"></div>
          <div class="bar-label" id="daily-labels"></div>
        </div>
      </div>
      <div class="card" style="margin-top: var(--s-3);">
        <div class="card-header"><span>Daily Runs</span></div>
        <div class="chart-container">
          <div class="bar-chart" id="runs-chart"></div>
          <div class="bar-label" id="runs-labels"></div>
        </div>
      </div>
    </div>
  </main>

  <!-- RIGHT PANEL -->
  <aside class="config-col">
    <div class="section-title">Fleet Summary</div>
    <div class="summary-metric"><span class="num">@@TOTAL_RUNS@@</span> runs</div>
    <div class="summary-metric"><span class="num">@@TOTAL_COST@@</span> total</div>
    <div class="summary-metric"><span class="num">@@ACTIVE_DAYS@@</span> active days</div>

    <div class="section-title">Waste Breakdown</div>
    <div class="summary-metric" style="font-size:14px;">
      @@SEV_BREAKDOWN@@
    </div>
    <div class="summary-metric">
      Potential savings: <span class="num">@@TOTAL_WASTE@@/mo</span>
    </div>

    <div class="section-title">Quick Commands</div>
    <div style="font-family: var(--font-mono); font-size: 12px; color: var(--c-text-dim); line-height: 2;">
      <div>fleet.py detect</div>
      <div>fleet.py scan --days 30</div>
      <div>fleet.py audit --json</div>
      <div>fleet.py report</div>
      <div>fleet.py dashboard</div>
    </div>

    <div class="version-footer">
      <div>Built by <a href="https://linkedin.com/in/alexgreensh" target="_blank" rel="noopener">Alex Greenshpun</a></div>
      <div class="social-icons">
        <a href="https://github.com/alexgreensh/token-optimizer" target="_blank" rel="noopener" title="GitHub" class="social-link">
          <svg width="18" height="18" viewBox="0 0 24 24" fill="currentColor"><path d="M12 0C5.37 0 0 5.37 0 12c0 5.31 3.435 9.795 8.205 11.385.6.105.825-.255.825-.57 0-.285-.015-1.23-.015-2.235-3.015.555-3.795-.735-4.035-1.41-.135-.345-.72-1.41-1.23-1.695-.42-.225-1.02-.78-.015-.795.945-.015 1.62.87 1.845 1.23 1.08 1.815 2.805 1.305 3.495.99.105-.78.42-1.305.765-1.605-2.67-.3-5.46-1.335-5.46-5.925 0-1.305.465-2.385 1.23-3.225-.12-.3-.54-1.53.12-3.18 0 0 1.005-.315 3.3 1.23.96-.27 1.98-.405 3-.405s2.04.135 3 .405c2.295-1.56 3.3-1.23 3.3-1.23.66 1.65.24 2.88.12 3.18.765.84 1.23 1.905 1.23 3.225 0 4.605-2.805 5.625-5.475 5.925.435.375.81 1.095.81 2.22 0 1.605-.015 2.895-.015 3.3 0 .315.225.69.825.57A12.02 12.02 0 0024 12c0-6.63-5.37-12-12-12z"/></svg>
        </a>
        <a href="https://linkedin.com/in/alexgreensh" target="_blank" rel="noopener" title="LinkedIn" class="social-link">
          <svg width="18" height="18" viewBox="0 0 24 24" fill="currentColor"><path d="M20.447 20.452h-3.554v-5.569c0-1.328-.027-3.037-1.852-3.037-1.853 0-2.136 1.445-2.136 2.939v5.667H9.351V9h3.414v1.561h.046c.477-.9 1.637-1.85 3.37-1.85 3.601 0 4.267 2.37 4.267 5.455v6.286zM5.337 7.433a2.062 2.062 0 01-2.063-2.065 2.064 2.064 0 112.063 2.065zm1.782 13.019H3.555V9h3.564v11.452zM22.225 0H1.771C.792 0 0 .774 0 1.729v20.542C0 23.227.792 24 1.771 24h20.451C23.2 24 24 23.227 24 22.271V1.729C24 .774 23.2 0 22.222 0h.003z"/></svg>
        </a>
      </div>
    </div>
  </aside>
</div>

<script>
var dailyData = @@DAILY_JSON@@;
var modelData = @@MODEL_JSON@@;

function esc(s) { return String(s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;'); }
function fmtCost(n) { return n >= 1000 ? '$' + n.toLocaleString(undefined, {maximumFractionDigits:0}) : '$' + n.toFixed(2); }

// Nav switching
document.querySelectorAll('.nav-item[data-view]').forEach(function(lnk) {
  lnk.addEventListener('click', function(e) {
    e.preventDefault();
    var v = this.getAttribute('data-view');
    document.querySelectorAll('.view').forEach(function(el) { el.classList.remove('active'); });
    document.querySelectorAll('.nav-item').forEach(function(n) { n.classList.remove('active'); });
    var target = document.getElementById('view-' + v);
    if (target) target.classList.add('active');
    this.classList.add('active');
    document.querySelector('.main-col').scrollTop = 0;
  });
});

// Daily cost chart
(function() {
  var chart = document.getElementById('daily-chart');
  var labels = document.getElementById('daily-labels');
  if (!chart || !dailyData.length) return;

  // Aggregate by date
  var byDate = {};
  dailyData.forEach(function(d) {
    byDate[d.date] = (byDate[d.date] || 0) + d.cost;
  });
  var dates = Object.keys(byDate).sort();
  var maxCost = Math.max.apply(null, dates.map(function(d) { return byDate[d]; })) || 1;

  dates.forEach(function(date) {
    var bar = document.createElement('div');
    bar.className = 'bar';
    bar.style.height = Math.max(2, (byDate[date] / maxCost) * 100) + '%';
    bar.title = date + ': ' + fmtCost(byDate[date]);
    chart.appendChild(bar);
  });

  if (dates.length > 0) {
    labels.innerHTML = '<span>' + dates[0] + '</span><span>' + dates[dates.length - 1] + '</span>';
  }

  // Runs chart
  var runsChart = document.getElementById('runs-chart');
  var runsLabels = document.getElementById('runs-labels');
  if (!runsChart) return;
  var byDateRuns = {};
  dailyData.forEach(function(d) {
    byDateRuns[d.date] = (byDateRuns[d.date] || 0) + d.runs;
  });
  var maxRuns = Math.max.apply(null, dates.map(function(d) { return byDateRuns[d] || 0; })) || 1;
  dates.forEach(function(date) {
    var bar = document.createElement('div');
    bar.className = 'bar';
    bar.style.height = Math.max(2, ((byDateRuns[date] || 0) / maxRuns) * 100) + '%';
    bar.style.background = '#3b82f6';
    bar.title = date + ': ' + (byDateRuns[date] || 0) + ' runs';
    runsChart.appendChild(bar);
  });
  if (dates.length > 0) {
    runsLabels.innerHTML = '<span>' + dates[0] + '</span><span>' + dates[dates.length - 1] + '</span>';
  }
})();

// Model mix
(function() {
  var container = document.getElementById('model-mix-content');
  if (!container) return;
  var html = '';

  for (var sys in modelData) {
    var models = modelData[sys];
    var totalCost = 0;
    models.forEach(function(m) { totalCost += m.cost; });
    if (totalCost <= 0) continue;

    html += '<div style="margin-bottom: var(--s-3);"><div style="font-size:13px;color:var(--c-text-dim);margin-bottom:4px;">' + esc(sys) + '</div>';
    html += '<div class="model-bar">';
    models.forEach(function(m) {
      var pct = (m.cost / totalCost * 100).toFixed(1);
      var cls = m.model.replace(/[^a-z0-9-]/g, '');
      html += '<div class="model-segment ' + cls + '" style="width:' + pct + '%" title="' + esc(m.model) + ': ' + pct + '% (' + fmtCost(m.cost) + ')"></div>';
    });
    html += '</div><div class="model-legend">';
    models.forEach(function(m) {
      var pct = (m.cost / totalCost * 100).toFixed(0);
      var cls = m.model.replace(/[^a-z0-9-]/g, '');
      html += '<div class="model-legend-item"><div class="model-legend-dot ' + cls + '"></div>' + esc(m.model) + ' ' + pct + '% (' + fmtCost(m.cost) + ')</div>';
    });
    html += '</div></div>';
  }

  container.innerHTML = html || '<div class="empty-state" style="padding:var(--s-3);">No model data.</div>';
})();
</script>
</body>
</html>`
