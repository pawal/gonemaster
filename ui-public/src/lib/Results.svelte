<script>
  import { onMount, onDestroy } from "svelte";
  import { t } from "../i18n.js";
  import { getResult, getAsnNames } from "../api.js";
  import { asnsOf } from "../asn.js";
  import { LEVELS, levelClass, bannerClass, worstLevel } from "../severity.js";
  import ShareButton from "./ShareButton.svelte";
  import DnssecChain from "./DnssecChain.svelte";
  import AsnNames from "./AsnNames.svelte";
  import GlossaryText from "./GlossaryText.svelte";

  // Force all <details> open before printing, restore after.
  let closedBeforePrint = [];
  function onBeforePrint() {
    closedBeforePrint = [...document.querySelectorAll("details:not([open])")];
    closedBeforePrint.forEach(d => d.setAttribute("open", ""));
  }
  function onAfterPrint() {
    closedBeforePrint.forEach(d => d.removeAttribute("open"));
    closedBeforePrint = [];
  }
  onMount(() => {
    window.addEventListener("beforeprint", onBeforePrint);
    window.addEventListener("afterprint", onAfterPrint);
  });
  onDestroy(() => {
    window.removeEventListener("beforeprint", onBeforePrint);
    window.removeEventListener("afterprint", onAfterPrint);
  });

  function levelCounts(arr) {
    const counts = {};
    for (const e of arr) {
      const l = e.level?.toUpperCase();
      if (l) counts[l] = (counts[l] ?? 0) + 1;
    }
    return LEVELS.filter((l) => counts[l]).map((l) => ({ level: l, count: counts[l] }));
  }

  let { publicID, domain = "", locale = "en", finishedAt = null, scoringEnabled = false, nameserverTimingsEnabled = true, dnssecChainEnabled = false, asnNamesEnabled = false, partial = false, ontestparent, onscore } = $props();

  let finishedStr = $derived((() => {
    if (!finishedAt) return "";
    const d = new Date(finishedAt);
    return d.getFullYear() > 2000 ? d.toISOString().slice(0, 16) : "";
  })());

  let entries = $state([]);
  let nameserverTimings = $state([]);
  let score = $state(null);
  let hasDnssecChain = $state(false);
  let loading = $state(true);
  let errorKey = $state("");
  const NOTICE_IDX = LEVELS.indexOf("NOTICE");
  function isNoticeOrAbove(level) {
    return LEVELS.indexOf(level?.toUpperCase()) >= NOTICE_IDX;
  }

  let openModules = $state(new Set());
  let openTestcases = $state(new Set());

  async function fetchResult(pid, loc) {
    loading = true;
    errorKey = "";
    score = null;
    hasDnssecChain = false;
    try {
      const res = await getResult(pid, loc);
      if (!res.ok) {
        errorKey = res.status === 404 ? "pub.expired_heading" : "pub.error_unknown";
        nameserverTimings = [];
        loading = false;
        return;
      }
      const data = await res.json();
      entries = data.raw?.entries ?? [];
      nameserverTimings = data.nameserver_timings ?? [];
      score = data.score ?? null;
      hasDnssecChain = data.has_dnssec_chain === true;
      loading = false;
      if (score?.grade) onscore?.({ publicID: pid, grade: score.grade });
    } catch (_) {
      errorKey = "pub.error_network";
      nameserverTimings = [];
      loading = false;
    }
  }

  $effect(() => {
    fetchResult(publicID, locale);
  });

  // AS holder names, keyed by the public ID they were fetched for.
  let asnNames = $state.raw({ pid: null, byAsn: new Map() });
  let asnNamesFetchedFor = null;
  let namesByAsn = $derived(asnNames.pid === publicID ? asnNames.byAsn : new Map());

  const isShown = (e) => e.message && e.message !== e.raw;

  async function fetchAsnNames(pid) {
    try {
      const res = await getAsnNames(pid);
      if (!res.ok) return;
      const data = await res.json();
      if (pid !== publicID) return;
      const byAsn = new Map();
      for (const holder of data?.asns ?? []) {
        if (Number.isInteger(holder?.asn) && holder.name) byAsn.set(holder.asn, holder);
      }
      asnNames = { pid, byAsn };
    } catch (_) { /* names are optional */ }
  }

  $effect(() => {
    if (!asnNamesEnabled || loading || errorKey) return;
    const pid = publicID;
    if (asnNamesFetchedFor === pid) return;
    if (!entries.some((e) => isShown(e) && asnsOf(e.args).length > 0)) return;
    asnNamesFetchedFor = pid;
    fetchAsnNames(pid);
  });

  // Group entries by module -> testcase, preserving insertion order.
  let modules = $derived(entries.reduce((acc, e) => {
    if (!acc[e.module]) acc[e.module] = {};
    const tc = e.testcase || "Unspecified";
    if (!acc[e.module][tc]) acc[e.module][tc] = [];
    acc[e.module][tc].push(e);
    return acc;
  }, {}));

  function allModuleEntries(mod) {
    return Object.values(mod).flat();
  }

  let moduleNames = $derived(Object.keys(modules).sort((a, b) => {
    if (a === "System") return -1;
    if (b === "System") return 1;
    return 0;
  }));
  let overallLevel = $derived(worstLevel(entries));
  let bannerCls = $derived(bannerClass(overallLevel));
  let statusKey = $derived(`pub.result_status_${bannerCls}`);

  // "Not a DNS zone" callout. Suggest the parent only when the engine found
  // exactly one real, non-root parent zone (never root, never a missing TLD).
  let noZone = $derived((() => {
    const child = entries.find((e) => e.tag === "B01_NO_CHILD");
    if (!child) return null;
    const tested = child.args?.domain_child || domain;
    const parents = entries
      .filter((e) => e.tag === "B01_PARENT_FOUND")
      .map((e) => (e.args?.domain || "").replace(/\.$/, ""))
      .filter((d) => d && d !== ".");
    const parent = parents.length === 1 ? parents[0] : null;
    return { tested, parent };
  })());

  // Testcases and modules that ended on an internal error.
  let incomplete = $derived(entries
    .filter((e) => e.tag === "TESTCASE_ERROR" || e.tag === "MODULE_ERROR")
    .map((e) => (e.tag === "TESTCASE_ERROR" ? e.args?.testcase : e.args?.module) || "")
    .filter((name, i, names) => name && names.indexOf(name) === i));

  // A failed run with nothing stored shows no findings card.
  let hidden = $derived(partial && !loading && !errorKey && entries.length === 0);

  // ── Scoring helpers ──────────────────────────────────────────────────────────

  // Fixed display order for scoring categories.
  const CAT_ORDER = ["dnssec", "nameserver_health", "connectivity", "zone_consistency"];

  const CAT_LABELS = {
    dnssec:             "DNSSEC",
    nameserver_health:  "Nameserver",
    connectivity:       "Connectivity",
    zone_consistency:   "Zone",
  };

  function catLabel(cat) {
    return CAT_LABELS[cat] ?? cat.replace(/_/g, " ");
  }

  // Maps a grade letter to a CSS variable name for consistent grade coloring.
  const GRADE_COLORS = {
    "A+": "var(--grade-aplus)", "A": "var(--grade-a)", "B": "var(--grade-b)",
    "C": "var(--grade-c)", "D": "var(--grade-d)", "F": "var(--grade-f)",
  };

  // Single grade color for all category bars (cohesive, not per-bar).
  let gradeColor = $derived(GRADE_COLORS[score?.grade] ?? "var(--grade-a)");

  // Sorted category entries in display order.
  let sortedCats = $derived(score?.categories
    ? CAT_ORDER.filter(c => c in score.categories).map(c => [c, score.categories[c]])
    : []);

  // Translate a bonus criterion key via i18n, falling back to humanised key.
  // Reactive so the template re-evaluates when $t changes (e.g. on locale switch).
  let bonusLabel = $derived((key) => {
    const k = `pub.score_bonus_${key}`;
    const s = $t(k);
    return s !== k ? s : key.replace(/_/g, " ");
  });

  // Number of unmet bonus criteria (null = not applicable, counts as met).
  let bonusMissing = $derived(score?.bonus?.criteria
    ? Object.entries(score.bonus.criteria)
        .filter(([k, v]) => k !== "no_warnings_or_errors" && v === false).length
    : 0);

  function formatTimingMs(value) {
    return `${Math.round(value)}`;
  }

  // rowStatus treats any status other than "unreachable"/"unresolved" as
  // ok so old rows (Status unset) keep rendering as they did.
  function rowStatus(item) {
    if (item.status === "unreachable" || item.status === "unresolved") {
      return item.status;
    }
    return "ok";
  }

  // formatTimingCell picks the cell content based on row status.
  // "∞" signals timeout (reachable address, engine never got an answer).
  // "-" signals there's nothing to measure (name never resolved).
  function formatTimingCell(item, value) {
    const s = rowStatus(item);
    if (s === "unreachable") return "∞";
    if (s === "unresolved") return "-";
    return formatTimingMs(value);
  }

  function formatSamplesCell(item) {
    const s = rowStatus(item);
    if (s === "unreachable") return "0";
    if (s === "unresolved") return "-";
    return `${item.count}`;
  }

  function formatAddressCell(item) {
    if (item.address) return item.address;
    return "-";
  }

  function statusLabelKey(item) {
    switch (rowStatus(item)) {
      case "unreachable": return "pub.ns_timing_status_unreachable";
      case "unresolved":  return "pub.ns_timing_status_unresolved";
      default:            return "";
    }
  }

  // Apply per-element style values via DOM API instead of inline `style="..."`,
  // which is blocked by the strict public-UI CSP (style-src 'self').
  const applyBarStyle = (node, params) => {
    const apply = ({ pct, color, delay }) => {
      node.style.setProperty("--bar-pct", `${pct}%`);
      node.style.setProperty("--bar-color", color);
      node.style.animationDelay = `${delay}ms`;
    };
    apply(params);
    return { update(p) { apply(p); } };
  };
</script>

{#if !hidden}
<div class="card stack" data-testid="results-view">
  {#if errorKey}
    <p class="error-box" role="alert">{$t(errorKey)}</p>
  {:else if loading}
    <p data-testid="results-loading">{$t("pub.progress_queued")}</p>
  {:else}
    {#if noZone}
      <div class="no-zone-callout" data-testid="no-zone-callout" role="alert">
        <span class="no-zone-icon" aria-hidden="true">⚠</span>
        <div class="no-zone-content">
          <p class="no-zone-heading">{$t("pub.no_zone_heading")}</p>
          <p class="no-zone-body">{$t("pub.no_zone_body", { domain: noZone.tested })}</p>
          {#if noZone.parent}
            <button
              type="button"
              class="no-zone-action"
              data-testid="no-zone-test-parent"
              onclick={() => ontestparent?.(noZone.parent)}
            >{$t("pub.no_zone_test_parent", { parent: noZone.parent })}</button>
          {/if}
        </div>
      </div>
    {/if}
    {#if incomplete.length > 0}
      <div class="no-zone-callout" data-testid="incomplete-callout" role="status">
        <span class="no-zone-icon" aria-hidden="true">⚠</span>
        <div class="no-zone-content">
          <p class="no-zone-heading">{$t("pub.incomplete_heading")}</p>
          <p class="no-zone-body">{$t("pub.incomplete_body", { names: incomplete.join(", ") })}</p>
        </div>
      </div>
    {/if}
    {#if scoringEnabled && score && domain}
      <div class="score-card" data-testid="score-card">
        <div class="score-left">
          <div class="grade-badge" data-grade={score.grade}>
            <span class="grade-letter">{score.grade}</span>
          </div>
          <div class="score-meta">
            <div class="score-domain">{domain}</div>
            <div class="score-number">{score.score}<span class="score-denom">/100</span></div>
            <div class="score-meta-row">
              {#if finishedStr}<span class="result-date">{finishedStr}</span>{/if}
              <ShareButton {publicID} {domain} score={scoringEnabled ? score : null} />
              <button type="button" class="print-button" onclick={() => window.print()}>{$t("pub.result_print")}</button>
            </div>
          </div>
        </div>
        {#if sortedCats.length > 0}
          <div class="score-cats">
            {#each sortedCats as [cat, res], i}
              <div class="score-cat-row" data-untested={res.tested === false ? "" : undefined}>
                <span class="score-cat-name">{catLabel(cat)}</span>
                <div class="score-cat-bar-track">
                  <div
                    class="score-cat-bar"
                    use:applyBarStyle={{ pct: res.tested === false ? 0 : res.score, color: gradeColor, delay: i * 60 }}
                  ></div>
                </div>
                <span class="score-cat-num">{res.tested === false ? "-" : res.score}</span>
              </div>
            {/each}
          </div>
        {/if}
      </div>
      {#if score.disabled_stacks?.length > 0}
        <p class="score-partial-notice">{$t("pub.score_partial", { stacks: score.disabled_stacks.join(", ") })}</p>
      {/if}
      {#if score.bonus?.criteria && Object.keys(score.bonus.criteria).length > 0}
        <details class="score-bonus">
          <summary class="score-bonus-summary">
            <span class="score-bonus-chevron"></span>
            <span class="score-bonus-title">{$t("pub.score_aplus_criteria")}</span>
            <span class="score-bonus-status" data-met={score.bonus.eligible ? "yes" : "no"}>
              {score.bonus.eligible ? $t("pub.score_aplus_achieved") : $t("pub.score_aplus_missing", { n: bonusMissing })}
            </span>
          </summary>
          <div class="score-bonus-list">
            {#each Object.entries(score.bonus.criteria).filter(([k]) => k !== "no_warnings_or_errors") as [key, val]}
              <div class="score-bonus-item" data-met={val === null ? "na" : val ? "yes" : "no"}>
                <span class="score-bonus-icon">{val === null ? "–" : val ? "✓" : "✗"}</span>
                <span>{bonusLabel(key)}</span>
              </div>
            {/each}
          </div>
        </details>
      {/if}
    {:else if domain}
      <div class="result-heading-row">
        <div>
          <h2 class="result-heading">{$t("pub.result_heading", { domain })}</h2>
          {#if finishedStr}<p class="result-date small">{finishedStr}</p>{/if}
        </div>
        <ShareButton {publicID} {domain} />
        <button type="button" class="print-button" onclick={() => window.print()}>{$t("pub.result_print")}</button>
      </div>
    {/if}

    {#if partial}
      <h3 data-testid="partial-heading">{$t("pub.partial_findings")}</h3>
    {:else}
      <div class="status-banner {bannerCls}" data-testid="result-banner" role="status">
        {$t(statusKey)}
      </div>
    {/if}
    {#each moduleNames as moduleName}
      {@const mod = modules[moduleName]}
      {@const modEntries = allModuleEntries(mod)}
      {@const modLevel = worstLevel(modEntries)}
      {@const testcases = Object.keys(mod)}
      <details
        class="module-card"
        data-testid="module-group"
        data-level={modLevel.toLowerCase()}
        open={openModules.has(moduleName)}
        ontoggle={(e) => { if (e.target.open) openModules.add(moduleName); else openModules.delete(moduleName); openModules = new Set(openModules); }}
      >
        <summary class="module-summary">
          <span class="module-chevron"></span>
          <span class="module-name">{moduleName}</span>
          <span class="module-badges">
            {#each levelCounts(modEntries) as { level, count }}
              <span class="level-pill {levelClass(level)}" data-testid="module-badge">{level} {count}</span>
            {/each}
          </span>
        </summary>
        <div class="module-entries">
          {#each testcases as tc}
            {@const tcEntries = mod[tc]}
            {@const tcLevel = worstLevel(tcEntries)}
            {@const tcKey = `pub.tc.${tc.toLowerCase()}`}
            {@const tcDesc = $t(tcKey)}
            {@const tcLongKey = `pub.tc_desc.${tc.toLowerCase()}`}
            {@const tcLong = $t(tcLongKey)}
            {@const tcTitle = tcDesc !== tcKey ? tcDesc : tc}
            {@const tcLongText = tcLong !== tcLongKey ? tcLong : null}
            {#if tc !== "Unspecified"}
              <details
                class="testcase-group"
                data-testid="testcase-group"
                open={isNoticeOrAbove(tcLevel) || openTestcases.has(tc)}
                ontoggle={(e) => { if (e.target.open) openTestcases.add(tc); else openTestcases.delete(tc); openTestcases = new Set(openTestcases); }}
              >
                <summary class="testcase-summary">
                  <span class="testcase-chevron"></span>
                  <span class="testcase-desc">{tcTitle}</span>
                  <span class="testcase-badge">
                    <span class="level-pill {levelClass(tcLevel)}">{tcLevel}</span>
                  </span>
                </summary>
                <div class="testcase-entries">
                  {#each tcEntries.filter(isShown) as entry}
                    {@const modKey = (entry.module ?? "").toLowerCase()}
                    {@const headerKey = entry.tag && modKey ? `pub.tag.${modKey}.${entry.tag}.header` : null}
                    {@const descKey = entry.tag && modKey ? `pub.tag.${modKey}.${entry.tag}.desc` : null}
                    {@const headerText = headerKey ? $t(headerKey) : null}
                    {@const descText = descKey ? $t(descKey) : null}
                    {@const tagHeader = headerText && headerText !== headerKey ? headerText : null}
                    {@const tagDesc = descText && descText !== descKey ? descText : null}
                    {@const hasExplanation = tcLongText || tagDesc}
                    <div class="result-row" data-testid="result-row">
                      <span class="result-row-caption" data-testid="result-row-caption">{tcTitle}</span>
                      <div class="result-row-main">
                        <span class="level-pill {levelClass(entry.level)}">{entry.level}</span>
                        <span class="result-message">
                          {#if tagHeader}<strong class="result-tag-header" data-testid="result-tag-header">{tagHeader}</strong>{" - "}{/if}{entry.message}
                        </span>
                      </div>
                      <AsnNames asns={asnsOf(entry.args)} names={namesByAsn} />
                      {#if hasExplanation}
                        <details class="result-explanation" data-testid="result-explanation">
                          <summary class="result-explanation-summary">
                            <span class="result-explanation-chevron"></span>
                            <span>{$t("pub.about_finding")}</span>
                          </summary>
                          <div class="result-explanation-body">
                            {#if tcLongText}
                              <p class="result-explanation-para result-explanation-para-test" data-testid="result-explanation-test"><GlossaryText text={tcLongText} /></p>
                            {/if}
                            {#if tagDesc}
                              <p class="result-explanation-para result-explanation-para-tag" data-testid="result-explanation-tag"><GlossaryText text={tagDesc} /></p>
                            {/if}
                          </div>
                        </details>
                      {/if}
                    </div>
                  {/each}
                </div>
              </details>
            {:else}
              {#each tcEntries.filter(isShown) as entry}
                {@const modKey = (entry.module ?? "").toLowerCase()}
                {@const headerKey = entry.tag && modKey ? `pub.tag.${modKey}.${entry.tag}.header` : null}
                {@const descKey = entry.tag && modKey ? `pub.tag.${modKey}.${entry.tag}.desc` : null}
                {@const headerText = headerKey ? $t(headerKey) : null}
                {@const descText = descKey ? $t(descKey) : null}
                {@const tagHeader = headerText && headerText !== headerKey ? headerText : null}
                {@const tagDesc = descText && descText !== descKey ? descText : null}
                {@const hasExplanation = tcLongText || tagDesc}
                <div class="result-row" data-testid="result-row">
                  <div class="result-row-main">
                    <span class="level-pill {levelClass(entry.level)}">{entry.level}</span>
                    <span class="result-message">
                      {#if tagHeader}<strong class="result-tag-header" data-testid="result-tag-header">{tagHeader}</strong>{" - "}{/if}{entry.message}
                    </span>
                  </div>
                  <AsnNames asns={asnsOf(entry.args)} names={namesByAsn} />
                  {#if hasExplanation}
                    <details class="result-explanation" data-testid="result-explanation">
                      <summary class="result-explanation-summary">
                        <span class="result-explanation-chevron"></span>
                        <span>{$t("pub.about_finding")}</span>
                      </summary>
                      <div class="result-explanation-body">
                        {#if tcLongText}
                          <p class="result-explanation-para result-explanation-para-test" data-testid="result-explanation-test"><GlossaryText text={tcLongText} /></p>
                        {/if}
                        {#if tagDesc}
                          <p class="result-explanation-para result-explanation-para-tag" data-testid="result-explanation-tag"><GlossaryText text={tagDesc} /></p>
                        {/if}
                      </div>
                    </details>
                  {/if}
                </div>
              {/each}
            {/if}
          {/each}
        </div>
      </details>
    {/each}
    {#if dnssecChainEnabled && hasDnssecChain}
      <DnssecChain {publicID} {domain} />
    {/if}
    {#if nameserverTimingsEnabled && nameserverTimings.length > 0}
      <details class="score-bonus ns-timings-card" data-testid="nameserver-timings">
        <summary class="score-bonus-summary ns-timings-summary">
          <span class="score-bonus-chevron"></span>
          <span class="score-bonus-title">{$t("pub.ns_timing_heading")}</span>
          <span class="ns-timings-summary-text">{$t("pub.ns_timing_subtitle")}</span>
        </summary>
        <div class="score-bonus-list ns-timings-content">
          <table class="ns-timings-table">
            <thead>
              <tr>
                <th scope="col">{$t("pub.ns_timing_nameserver")}</th>
                <th scope="col">{$t("pub.ns_timing_ip")}</th>
                <th scope="col" class="ns-timings-num">{$t("pub.ns_timing_avg_ms")}</th>
                <th scope="col" class="ns-timings-num">{$t("pub.ns_timing_min_ms")}</th>
                <th scope="col" class="ns-timings-num">{$t("pub.ns_timing_max_ms")}</th>
                <th scope="col" class="ns-timings-num">{$t("pub.ns_timing_samples")}</th>
              </tr>
            </thead>
            <tbody>
              {#each nameserverTimings as item}
                {@const status = rowStatus(item)}
                <tr data-testid="nameserver-timing-row" class="ns-timings-row ns-timings-row-{status}" data-status={status}>
                  <td class="ns-timings-name">
                    <span>{item.nameserver}</span>
                    {#if statusLabelKey(item)}
                      <span class="ns-timings-badge ns-timings-badge-{status}">{$t(statusLabelKey(item))}</span>
                    {/if}
                  </td>
                  <td class="ns-timings-ip">{formatAddressCell(item)}</td>
                  <td class="ns-timings-num ns-timings-avg">{formatTimingCell(item, item.avg_ms)}</td>
                  <td class="ns-timings-num">{formatTimingCell(item, item.min_ms)}</td>
                  <td class="ns-timings-num">{formatTimingCell(item, item.max_ms)}</td>
                  <td class="ns-timings-num">{formatSamplesCell(item)}</td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      </details>
    {/if}
  {/if}
</div>
{/if}

<style>
  /* Prominent alert when the tested name is not a DNS zone. Mirrors the
     .status-banner.error palette (kept on both themes, like that banner). */
  .no-zone-callout {
    display: flex;
    gap: 14px;
    align-items: flex-start;
    padding: 16px 18px;
    border-radius: var(--radius);
    background: #fff7ed;
    border: 1px solid #fdba74;
    border-left: 4px solid #ea580c;
    color: #9a3412;
  }
  .no-zone-icon {
    flex-shrink: 0;
    font-size: 1.4rem;
    line-height: 1.3;
  }
  .no-zone-content {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .no-zone-heading {
    margin: 0;
    font-weight: 700;
    font-size: var(--text-base);
  }
  .no-zone-body {
    margin: 0;
    font-size: var(--text-sm);
  }
  .no-zone-action {
    margin-top: 6px;
    align-self: flex-start;
  }
</style>
