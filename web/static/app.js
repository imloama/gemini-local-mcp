(() => {
  const KEY_STORAGE = "gemini_local_mcp_admin_key";
  let state = {
    range: "24h",
    refreshMs: 10000,
    timer: null,
    lastData: {
      timeseries: [],
      tools: [],
      rttMetrics: []
    }
  };

  const $ = (id) => document.getElementById(id);
  const tooltip = $("chart-tooltip");

  function getKey() {
    return sessionStorage.getItem(KEY_STORAGE) || "";
  }

  function setKey(k) {
    sessionStorage.setItem(KEY_STORAGE, k);
  }

  function clearKey() {
    sessionStorage.removeItem(KEY_STORAGE);
  }

  function showAuthModal(msg = "") {
    $("auth-modal").classList.remove("hidden");
    const errEl = $("auth-error");
    if (msg) {
      errEl.textContent = msg;
      errEl.classList.remove("hidden");
    } else {
      errEl.classList.add("hidden");
    }
    $("api-key-input").focus();
  }

  function hideAuthModal() {
    $("auth-modal").classList.add("hidden");
    $("auth-error").classList.add("hidden");
    $("api-key-input").value = "";
  }

  async function apiFetch(url, method = "GET") {
    const key = getKey();
    if (!key) {
      showAuthModal();
      throw new Error("missing_key");
    }
    const res = await fetch(url, {
      method,
      headers: { "X-API-Key": key }
    });
    if (res.status === 401) {
      clearKey();
      showAuthModal("API Key 无效或已失效，请重新输入。");
      throw new Error("unauthorized");
    }
    if (!res.ok) {
      throw new Error(`HTTP ${res.status}`);
    }
    return res.json();
  }

  function formatBytes(bytes) {
    const n = Number(bytes || 0);
    if (n === 0) return "0 B";
    const units = ["B", "KB", "MB", "GB", "TB"];
    const i = Math.min(Math.floor(Math.log(n) / Math.log(1024)), units.length - 1);
    const val = n / Math.pow(1024, i);
    return `${val >= 100 || i === 0 ? val.toFixed(0) : val.toFixed(2)} ${units[i]}`;
  }

  function formatDurationSec(sec) {
    sec = Number(sec || 0);
    const d = Math.floor(sec / 86400);
    const h = Math.floor((sec % 86400) / 3600);
    const m = Math.floor((sec % 3600) / 60);
    const s = sec % 60;
    if (d > 0) return `${d}d ${h}h ${m}m`;
    if (h > 0) return `${h}h ${m}m`;
    if (m > 0) return `${m}m ${s}s`;
    return `${s}s`;
  }

  function formatTs(unixSec, short = false) {
    const d = new Date(unixSec * 1000);
    const pad = (v) => String(v).padStart(2, "0");
    if (short) {
      if (state.range === "7d" || state.range === "30d") {
        return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:00`;
      }
      return `${pad(d.getHours())}:${pad(d.getMinutes())}`;
    }
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  }

  function escapeHTML(str) {
    return String(str || "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  // ---- Render KPIs & Tables ----
  function renderOverview(data) {
    const rt = data.realtime || {};
    const ov = data.overview || {};

    const pill = $("kpi-status-pill");
    if (rt.agent_online) {
      pill.textContent = "● 在线";
      pill.className = "pill pill-ok";
      $("kpi-agent-id").textContent = rt.agent_id || "unknown";
      $("kpi-agent-sub").textContent = `运行时长 ${formatDurationSec(rt.uptime_seconds)} · IP ${rt.agent_remote_addr || "-"}`;
    } else {
      pill.textContent = "● 离线";
      pill.className = "pill pill-error";
      $("kpi-agent-id").textContent = "未连接";
      $("kpi-agent-sub").textContent = "等待本地 Agent 发起 WebSocket 连接";
    }

    $("kpi-inflight").textContent = `并发: ${rt.in_flight_requests || 0}`;
    $("kpi-total-calls").textContent = (ov.total_calls || 0).toLocaleString();
    $("kpi-calls-sub").textContent = `成功 ${ov.success_calls || 0} · 失败 ${ov.error_calls || 0} · 超时 ${ov.timeout_calls || 0}`;

    const rate = ov.total_calls > 0 ? `${Number(ov.success_rate || 0).toFixed(1)}%` : "100%";
    $("kpi-success-rate").textContent = rate;
    $("kpi-latency-sub").textContent = `平均耗时 ${Math.round(ov.avg_duration_ms || 0)} ms`;

    const totalBytes = (ov.total_req_bytes || 0) + (ov.total_resp_bytes || 0);
    $("kpi-traffic").textContent = formatBytes(totalBytes);
    $("kpi-traffic-sub").textContent = `上行 ${formatBytes(ov.total_req_bytes)} · 下行 ${formatBytes(ov.total_resp_bytes)}`;

    const rttPill = $("kpi-rtt-pill");
    if (rt.agent_online) {
      rttPill.textContent = `RTT ${rt.last_rtt_ms || 0} ms`;
      rttPill.className = (rt.last_rtt_ms || 0) > 200 ? "pill pill-warn" : "pill pill-ok";
    } else {
      rttPill.textContent = "RTT -- ms";
      rttPill.className = "pill pill-muted";
    }

    renderRegisteredTools(rt.registered_tools || []);
  }

  function renderRegisteredTools(tools) {
    $("registered-count").textContent = `${tools.length} 个工具`;
    const grid = $("tools-grid");
    if (!tools.length) {
      grid.innerHTML = `<div class="empty-state">暂无在线 Agent 注册的 MCP 工具</div>`;
      return;
    }
    grid.innerHTML = tools.map((t) => {
      const cat = t.category || "other";
      const pillClass = cat === "fs" ? "pill-info" : cat === "skill" ? "pill-purple" : "pill-muted";
      return `
        <div class="tool-chip">
          <div class="tool-chip-head">
            <span class="tool-name">${escapeHTML(t.name)}</span>
            <span class="pill ${pillClass}">${escapeHTML(cat)}</span>
          </div>
          <p class="tool-desc">${escapeHTML(t.description || "无描述")}</p>
        </div>
      `;
    }).join("");
  }

  function renderOAuth(clients, tokens) {
    const cBody = $("oauth-clients-tbody");
    if (!clients || !clients.length) {
      cBody.innerHTML = `<tr><td colspan="6" class="empty-cell">暂无已注册 OAuth 客户端</td></tr>`;
    } else {
      cBody.innerHTML = clients.map((c) => {
        const srcPill = c.source === "static" ? "pill-purple" : "pill-info";
        const uris = (c.redirect_uris || []).join(", ");
        const actionBtn = c.source === "dcr"
          ? `<button class="btn btn-ghost" style="padding:3px 9px;font-size:12px" data-del-client="${escapeHTML(c.client_id)}">删除并吊销</button>`
          : `<span class="muted-text">YAML 配置</span>`;
        return `
          <tr>
            <td>${escapeHTML(c.client_name || "-")}</td>
            <td class="mono">${escapeHTML(c.client_id)}</td>
            <td><span class="pill ${srcPill}">${escapeHTML(c.source || "dcr")}</span></td>
            <td class="mono">${escapeHTML(c.token_endpoint_auth_method || "-")}</td>
            <td class="mono" style="max-width:260px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap" title="${escapeHTML(uris)}">${escapeHTML(uris)}</td>
            <td>${actionBtn}</td>
          </tr>
        `;
      }).join("");
    }

    const tBody = $("oauth-tokens-tbody");
    const nowSec = Math.floor(Date.now() / 1000);
    const activeCount = (tokens || []).filter((t) => !t.revoked && t.expires_at > nowSec).length;
    $("oauth-token-count").textContent = `${activeCount} 个有效令牌`;

    if (!tokens || !tokens.length) {
      tBody.innerHTML = `<tr><td colspan="7" class="empty-cell">暂无 OAuth 令牌记录</td></tr>`;
    } else {
      tBody.innerHTML = tokens.map((t) => {
        const expired = t.expires_at <= nowSec;
        const stPill = t.revoked
          ? `<span class="pill pill-error">已吊销</span>`
          : expired
            ? `<span class="pill pill-muted">已过期</span>`
            : `<span class="pill pill-ok">有效</span>`;
        const revokeBtn = (!t.revoked && !expired)
          ? `<button class="btn btn-ghost" style="padding:3px 9px;font-size:12px" data-revoke-token="${escapeHTML(t.token_id)}">吊销</button>`
          : `<span class="muted-text">-</span>`;
        return `
          <tr>
            <td><span class="pill ${t.token_type === "refresh" ? "pill-purple" : "pill-info"}">${escapeHTML(t.token_type)}</span></td>
            <td class="mono">${escapeHTML(t.client_id)}</td>
            <td class="mono">${escapeHTML(t.user_id)}</td>
            <td class="mono">${escapeHTML(t.scope || "-")}</td>
            <td class="mono">${formatTs(t.expires_at)}</td>
            <td>${stPill}</td>
            <td>${revokeBtn}</td>
          </tr>
        `;
      }).join("");
    }
  }

  function renderInvocations(rows) {
    const tbody = $("invocations-tbody");
    if (!rows || !rows.length) {
      tbody.innerHTML = `<tr><td colspan="8" class="empty-cell">当前筛选条件下暂无调用记录</td></tr>`;
      return;
    }
    tbody.innerHTML = rows.map((r) => {
      const stClass = r.status === "ok" ? "pill-ok" : r.status === "timeout" ? "pill-warn" : "pill-error";
      const catClass = r.category === "fs" ? "pill-info" : r.category === "skill" ? "pill-purple" : "pill-muted";
      return `
        <tr>
          <td class="mono">${formatTs(r.created_at)}</td>
          <td class="mono">${escapeHTML(r.tool_name)}</td>
          <td><span class="pill ${catClass}">${escapeHTML(r.category)}</span></td>
          <td class="mono">${escapeHTML(r.agent_id)}</td>
          <td><span class="pill ${stClass}">${escapeHTML(r.status)}</span></td>
          <td class="mono">${r.duration_ms} ms</td>
          <td class="mono">${formatBytes(r.req_bytes)} / ${formatBytes(r.resp_bytes)}</td>
          <td class="err-cell" title="${escapeHTML(r.error_msg || "")}">${escapeHTML(r.error_msg || "-")}</td>
        </tr>
      `;
    }).join("");
  }

  // ---- HiDPI Canvas Helpers ----
  function setupCanvas(canvas) {
    const rect = canvas.parentElement.getBoundingClientRect();
    const dpr = window.devicePixelRatio || 1;
    const w = Math.max(200, Math.floor(rect.width));
    const h = Math.max(180, Math.floor(rect.height));
    canvas.width = w * dpr;
    canvas.height = h * dpr;
    const ctx = canvas.getContext("2d");
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, w, h);
    return { ctx, w, h };
  }

  function drawEmpty(ctx, w, h, text) {
    ctx.fillStyle = "#64748b";
    ctx.font = "13px sans-serif";
    ctx.textAlign = "center";
    ctx.fillText(text, w / 2, h / 2);
  }

  function bindCanvasHover(canvas, getHit) {
    canvas.onmousemove = (e) => {
      const rect = canvas.getBoundingClientRect();
      const x = e.clientX - rect.left;
      const y = e.clientY - rect.top;
      const html = getHit(x, y);
      if (html) {
        tooltip.innerHTML = html;
        tooltip.classList.remove("hidden");
        tooltip.style.left = `${Math.min(e.clientX + 14, window.innerWidth - 240)}px`;
        tooltip.style.top = `${Math.max(e.clientY - 40, 10)}px`;
      } else {
        tooltip.classList.add("hidden");
      }
    };
    canvas.onmouseleave = () => tooltip.classList.add("hidden");
  }

  // ---- Chart 1 & 2: Dual Series Line/Area Chart ----
  function drawTimeChart(canvasId, points, series, yFmt) {
    const canvas = $(canvasId);
    const { ctx, w, h } = setupCanvas(canvas);
    if (!points || !points.length) {
      drawEmpty(ctx, w, h, "该时段暂无统计数据");
      bindCanvasHover(canvas, () => null);
      return;
    }

    const pad = { top: 18, right: 16, bottom: 28, left: 54 };
    const cw = w - pad.left - pad.right;
    const ch = h - pad.top - pad.bottom;

    let maxVal = 1;
    for (const p of points) {
      for (const s of series) {
        maxVal = Math.max(maxVal, Number(p[s.key] || 0));
      }
    }
    maxVal = maxVal * 1.15;

    // Gridlines
    const ticks = 4;
    ctx.strokeStyle = "#1f2937";
    ctx.lineWidth = 1;
    ctx.fillStyle = "#94a3b8";
    ctx.font = "11px monospace";
    ctx.textAlign = "right";
    for (let i = 0; i <= ticks; i++) {
      const y = pad.top + ch - (ch * i) / ticks;
      ctx.beginPath();
      ctx.moveTo(pad.left, y);
      ctx.lineTo(w - pad.right, y);
      ctx.stroke();
      ctx.fillText(yFmt((maxVal * i) / ticks), pad.left - 8, y + 4);
    }

    const xPos = (idx) => {
      if (points.length === 1) return pad.left + cw / 2;
      return pad.left + (cw * idx) / (points.length - 1);
    };
    const yPos = (val) => pad.top + ch - (ch * val) / maxVal;

    // X-axis labels (max 6)
    ctx.textAlign = "center";
    const step = Math.max(1, Math.ceil(points.length / 6));
    for (let i = 0; i < points.length; i += step) {
      ctx.fillText(formatTs(points[i].timestamp, true), xPos(i), h - 8);
    }

    // Series
    series.forEach((s) => {
      ctx.beginPath();
      points.forEach((p, idx) => {
        const x = xPos(idx);
        const y = yPos(Number(p[s.key] || 0));
        if (idx === 0) ctx.moveTo(x, y);
        else ctx.lineTo(x, y);
      });
      ctx.strokeStyle = s.color;
      ctx.lineWidth = 2;
      ctx.stroke();

      if (s.fill) {
        ctx.lineTo(xPos(points.length - 1), pad.top + ch);
        ctx.lineTo(xPos(0), pad.top + ch);
        ctx.closePath();
        ctx.fillStyle = s.fill;
        ctx.fill();
      }

      // Data points
      ctx.fillStyle = s.color;
      points.forEach((p, idx) => {
        ctx.beginPath();
        ctx.arc(xPos(idx), yPos(Number(p[s.key] || 0)), 3, 0, Math.PI * 2);
        ctx.fill();
      });
    });

    bindCanvasHover(canvas, (mx, my) => {
      if (mx < pad.left || mx > w - pad.right || my < pad.top || my > pad.top + ch) return null;
      let nearest = 0;
      let bestDist = Infinity;
      points.forEach((_, i) => {
        const d = Math.abs(xPos(i) - mx);
        if (d < bestDist) {
          bestDist = d;
          nearest = i;
        }
      });
      const pt = points[nearest];
      const lines = series.map((s) => `<div><span style="color:${s.color}">●</span> ${s.label}: <b>${yFmt(pt[s.key] || 0)}</b></div>`);
      return `<div style="color:#94a3b8;margin-bottom:4px">${formatTs(pt.timestamp)}</div>${lines.join("")}`;
    });
  }

  // ---- Chart 3: Top Tools Horizontal Bars ----
  function drawToolsChart(tools) {
    const canvas = $("chart-tools");
    const { ctx, w, h } = setupCanvas(canvas);
    const list = (tools || []).slice(0, 8);
    if (!list.length) {
      drawEmpty(ctx, w, h, "该时段暂无工具调用统计");
      bindCanvasHover(canvas, () => null);
      return;
    }

    const pad = { top: 10, right: 78, bottom: 10, left: 150 };
    const cw = Math.max(40, w - pad.left - pad.right);
    const ch = h - pad.top - pad.bottom;
    const rowH = ch / list.length;
    const barH = Math.min(18, rowH * 0.58);
    const maxCalls = Math.max(1, ...list.map((t) => t.total_calls));

    list.forEach((t, i) => {
      const yCenter = pad.top + rowH * i + rowH / 2;
      const barW = (cw * t.total_calls) / maxCalls;

      // Label
      ctx.fillStyle = "#e2e8f0";
      ctx.font = "12px monospace";
      ctx.textAlign = "right";
      const label = t.tool_name.length > 20 ? t.tool_name.slice(0, 19) + "…" : t.tool_name;
      ctx.fillText(label, pad.left - 10, yCenter + 4);

      // Bar background
      ctx.fillStyle = "#1e293b";
      ctx.fillRect(pad.left, yCenter - barH / 2, cw, barH);

      // Bar value
      ctx.fillStyle = t.category === "skill" ? "#8b5cf6" : "#3b82f6";
      ctx.fillRect(pad.left, yCenter - barH / 2, Math.max(3, barW), barH);

      // Value & Latency text
      ctx.fillStyle = "#94a3b8";
      ctx.font = "11px monospace";
      ctx.textAlign = "left";
      ctx.fillText(`${t.total_calls} (${Math.round(t.avg_duration_ms)}ms)`, pad.left + cw + 8, yCenter + 4);
    });

    bindCanvasHover(canvas, (mx, my) => {
      if (my < pad.top || my > pad.top + ch) return null;
      const idx = Math.floor((my - pad.top) / rowH);
      const t = list[idx];
      if (!t) return null;
      return `
        <div><b>${escapeHTML(t.tool_name)}</b> (${escapeHTML(t.category)})</div>
        <div>调用次数: <b>${t.total_calls}</b> · 异常: <b>${t.error_calls}</b></div>
        <div>平均耗时: <b>${Math.round(t.avg_duration_ms)} ms</b> · 流量: <b>${formatBytes(t.total_bytes)}</b></div>
      `;
    });
  }

  // ---- Chart 4: RTT Heartbeat Line ----
  function drawRTTChart(metrics) {
    const heartbeats = (metrics || [])
      .filter((m) => m.event_type === "heartbeat")
      .reverse();

    const summary = $("rtt-summary");
    if (heartbeats.length) {
      const avg = Math.round(heartbeats.reduce((a, b) => a + b.rtt_ms, 0) / heartbeats.length);
      const max = Math.max(...heartbeats.map((h) => h.rtt_ms));
      summary.textContent = `采样 ${heartbeats.length} 次 · 平均 ${avg}ms · 峰值 ${max}ms`;
    } else {
      summary.textContent = "暂无心跳采样";
    }

    const points = heartbeats.map((m) => ({
      timestamp: m.created_at,
      rtt_ms: m.rtt_ms
    }));
    drawTimeChart(
      "chart-rtt",
      points,
      [{ key: "rtt_ms", label: "心跳 RTT", color: "#10b981", fill: "rgba(16,185,129,0.16)" }],
      (v) => `${Math.round(v)}ms`
    );
  }

  function redrawAllCharts() {
    drawTimeChart(
      "chart-calls",
      state.lastData.timeseries,
      [
        { key: "calls", label: "总调用", color: "#3b82f6", fill: "rgba(59,130,246,0.18)" },
        { key: "errors", label: "异常/超时", color: "#ef4444", fill: "rgba(239,68,68,0.14)" }
      ],
      (v) => Math.round(v).toString()
    );

    drawTimeChart(
      "chart-traffic",
      state.lastData.timeseries,
      [
        { key: "resp_bytes", label: "下行响应", color: "#06b6d4", fill: "rgba(6,182,212,0.16)" },
        { key: "req_bytes", label: "上行请求", color: "#8b5cf6", fill: "rgba(139,92,246,0.16)" }
      ],
      (v) => formatBytes(v)
    );

    drawToolsChart(state.lastData.tools);
    drawRTTChart(state.lastData.rttMetrics);
  }

  async function refreshAll() {
    if (!getKey()) {
      showAuthModal();
      return;
    }
    const r = encodeURIComponent(state.range);
    const toolFilter = encodeURIComponent($("filter-tool").value.trim());
    const statusFilter = encodeURIComponent($("filter-status").value);

    try {
      const [overview, timeseries, tools, agents, invocations, oauthClients, oauthTokens] = await Promise.all([
        apiFetch(`/api/v1/stats/overview?range=${r}`),
        apiFetch(`/api/v1/stats/timeseries?range=${r}`),
        apiFetch(`/api/v1/stats/tools?range=${r}`),
        apiFetch(`/api/v1/stats/agents?range=${r}&limit=120`),
        apiFetch(`/api/v1/stats/invocations?limit=50&tool=${toolFilter}&status=${statusFilter}`),
        apiFetch(`/api/v1/oauth/clients`).catch(() => []),
        apiFetch(`/api/v1/oauth/tokens`).catch(() => [])
      ]);

      renderOverview(overview);
      renderOAuth(oauthClients, oauthTokens);
      renderInvocations(invocations);

      state.lastData = {
        timeseries: timeseries || [],
        tools: tools || [],
        rttMetrics: (agents && agents.metrics) || []
      };
      redrawAllCharts();

      $("last-updated").textContent = `上次同步: ${new Date().toLocaleTimeString()}`;
    } catch (err) {
      if (err.message !== "unauthorized" && err.message !== "missing_key") {
        console.error("刷新监控数据失败:", err);
      }
    }
  }

  function resetAutoRefresh() {
    if (state.timer) {
      clearInterval(state.timer);
      state.timer = null;
    }
    if (state.refreshMs > 0) {
      state.timer = setInterval(refreshAll, state.refreshMs);
    }
  }

  // ---- Event Listeners ----
  $("auth-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    const key = $("api-key-input").value.trim();
    if (!key) return;
    setKey(key);
    try {
      await apiFetch("/api/v1/status");
      hideAuthModal();
      await refreshAll();
      resetAutoRefresh();
    } catch (_) {
      // error already shown by apiFetch
    }
  });

  $("range-selector").addEventListener("click", (e) => {
    const btn = e.target.closest("button[data-range]");
    if (!btn) return;
    state.range = btn.dataset.range;
    $("range-selector").querySelectorAll("button").forEach((b) => b.classList.remove("active"));
    btn.classList.add("active");
    refreshAll();
  });

  $("refresh-select").addEventListener("change", (e) => {
    state.refreshMs = Number(e.target.value);
    resetAutoRefresh();
  });

  $("refresh-btn").addEventListener("click", refreshAll);
  $("apply-filter-btn").addEventListener("click", refreshAll);
  $("logout-btn").addEventListener("click", () => {
    clearKey();
    if (state.timer) clearInterval(state.timer);
    showAuthModal("已清除当前会话密钥。");
  });

  document.addEventListener("click", async (e) => {
    const revBtn = e.target.closest("button[data-revoke-token]");
    if (revBtn) {
      const id = revBtn.dataset.revokeToken;
      if (confirm("确认吊销该 OAuth 令牌？吊销后对应客户端需重新授权。")) {
        await apiFetch(`/api/v1/oauth/tokens/${encodeURIComponent(id)}`, "DELETE");
        refreshAll();
      }
      return;
    }
    const delBtn = e.target.closest("button[data-del-client]");
    if (delBtn) {
      const id = delBtn.dataset.delClient;
      if (confirm(`确认删除动态客户端 ${id} 并吊销其全部令牌？`)) {
        await apiFetch(`/api/v1/oauth/clients/${encodeURIComponent(id)}`, "DELETE");
        refreshAll();
      }
    }
  });

  window.addEventListener("resize", () => redrawAllCharts());

  // Bootstrap
  if (getKey()) {
    refreshAll();
    resetAutoRefresh();
  } else {
    showAuthModal();
  }
})();
