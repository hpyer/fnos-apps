// Persistent traffic statistics for the overview page.
//
// The manager samples mihomo `/connections` and hands the totals and per-connection
// deltas to this module. Everything here is in-memory and synchronous so the rules
// (session deltas, day buckets, rankings, heatmap grid) stay easy to test; the
// manager owns the timer and the `stats.json` persistence.

export const STATS_VERSION = 1;
export const HEATMAP_DAYS = 365;
export const RETENTION_DAYS = 400;
export const ENTITY_LIMIT = 200;
export const TOP_LIMIT = 20;

const DAY_KEY = /^\d{4}-\d{2}-\d{2}$/;
const NAME_LIMIT = 120;

function toCount(value) {
  const number = Number(value);
  return Number.isFinite(number) && number > 0 ? number : 0;
}

function nameKey(value) {
  const name = typeof value === 'string' ? value.trim() : '';
  return name ? name.slice(0, NAME_LIMIT) : '';
}

function emptyTotals() {
  return { up: 0, down: 0 };
}

function emptyDay() {
  return { up: 0, down: 0, proxyUp: 0, proxyDown: 0, directUp: 0, directDown: 0 };
}

function addDay(target, source) {
  target.up += source.up;
  target.down += source.down;
  target.proxyUp += source.proxyUp;
  target.proxyDown += source.proxyDown;
  target.directUp += source.directUp;
  target.directDown += source.directDown;
}

function pad(value) {
  return String(value).padStart(2, '0');
}

export function localDateKey(ms) {
  const date = new Date(ms);
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
}

function startOfLocalDay(ms) {
  const date = new Date(ms);
  return new Date(date.getFullYear(), date.getMonth(), date.getDate()).getTime();
}

function addDays(ms, days) {
  const date = new Date(ms);
  date.setDate(date.getDate() + days);
  return date.getTime();
}

function startOfWeek(ms) {
  const date = new Date(startOfLocalDay(ms));
  return addDays(date.getTime(), -((date.getDay() + 6) % 7));
}

function endOfWeek(ms) {
  return addDays(startOfWeek(ms), 6);
}

const DIRECT_TARGETS = new Set(['DIRECT', 'REJECT', 'REJECT-DROP', 'PASS', 'COMPATIBLE']);

/**
 * Resolve one connection chain into the traffic buckets it belongs to.
 * Chain order in mihomo is not part of the API contract, so a name is classified
 * by topology membership (groups have an `all` list in `/proxies`) instead.
 */
export function classifyChains(chains, topology) {
  const list = (Array.isArray(chains) ? chains : []).filter(name => typeof name === 'string' && name);
  const directTarget = list.some(name => DIRECT_TARGETS.has(name));
  const meaningful = list.filter(name => !DIRECT_TARGETS.has(name));
  if (!meaningful.length) return { kind: 'direct', groups: [], node: '', provider: '' };
  if (!topology) return { kind: directTarget ? 'direct' : 'proxy', groups: [], node: '', provider: '' };
  const groups = [];
  let node = '';
  const nodeSet = topology.nodes instanceof Set ? topology.nodes : null;
  for (const name of meaningful) {
    if (topology.groups?.has(name)) groups.push(name);
    else if (!node && (!nodeSet || nodeSet.size === 0 || nodeSet.has(name))) node = name;
  }
  const kind = directTarget && !node ? 'direct' : 'proxy';
  const provider = node && topology.providers instanceof Map ? (topology.providers.get(node) || '') : '';
  return { kind, groups, node, provider };
}

function readTotals(value) {
  return { up: toCount(value?.up), down: toCount(value?.down) };
}

function readEntityMap(value) {
  const map = new Map();
  if (!value || typeof value !== 'object') return map;
  for (const [rawName, totals] of Object.entries(value)) {
    const name = nameKey(rawName);
    if (!name || !totals || typeof totals !== 'object') continue;
    map.set(name, readTotals(totals));
  }
  return map;
}

function addEntity(map, names, up, down) {
  const list = Array.isArray(names) ? names : (typeof names === 'string' && names ? [names] : []);
  for (const rawName of list) {
    const name = nameKey(rawName);
    if (!name) continue;
    const totals = map.get(name);
    if (totals) {
      totals.up += up;
      totals.down += down;
    } else {
      map.set(name, { up, down });
    }
  }
}

function entitySnapshot(map) {
  const result = {};
  for (const [name, totals] of map) result[name] = { ...totals };
  return result;
}

function ranked(map, limit) {
  return [...map.entries()]
    .map(([name, totals]) => ({ name, up: totals.up, down: totals.down, total: totals.up + totals.down }))
    .sort((left, right) => right.total - left.total || left.name.localeCompare(right.name))
    .slice(0, limit);
}

function distribution(day, previous) {
  return {
    up: day.up,
    down: day.down,
    proxy: { up: day.proxyUp, down: day.proxyDown },
    direct: { up: day.directUp, down: day.directDown },
    previous: { up: previous.up, down: previous.down },
  };
}

export class TrafficStats {
  constructor({ now = Date.now } = {}) {
    this.now = typeof now === 'function' ? now : Date.now;
    this.cumulative = emptyTotals();
    this.session = emptyTotals();
    this.days = new Map();
    this.groups = new Map();
    this.nodes = new Map();
    this.providers = new Map();
    this.updatedAt = '';
  }

  /** Restore a persisted snapshot. Returns false when the payload is not usable. */
  load(snapshot) {
    if (!snapshot || typeof snapshot !== 'object' || Number(snapshot.version) !== STATS_VERSION) return false;
    this.cumulative = readTotals(snapshot.cumulative);
    this.session = readTotals(snapshot.session);
    this.days = new Map();
    if (snapshot.days && typeof snapshot.days === 'object') {
      for (const [key, value] of Object.entries(snapshot.days)) {
        if (!DAY_KEY.test(key) || !value || typeof value !== 'object') continue;
        this.days.set(key, {
          up: toCount(value.up),
          down: toCount(value.down),
          proxyUp: toCount(value.proxyUp),
          proxyDown: toCount(value.proxyDown),
          directUp: toCount(value.directUp),
          directDown: toCount(value.directDown),
        });
      }
    }
    this.groups = readEntityMap(snapshot.groups);
    this.nodes = readEntityMap(snapshot.nodes);
    this.providers = readEntityMap(snapshot.providers);
    this.updatedAt = typeof snapshot.updatedAt === 'string' ? snapshot.updatedAt : '';
    this.prune(this.now());
    this.pruneEntities();
    return true;
  }

  snapshot() {
    const days = {};
    for (const key of [...this.days.keys()].sort()) days[key] = { ...this.days.get(key) };
    return {
      version: STATS_VERSION,
      cumulative: { ...this.cumulative },
      session: { ...this.session },
      days,
      groups: entitySnapshot(this.groups),
      nodes: entitySnapshot(this.nodes),
      providers: entitySnapshot(this.providers),
      updatedAt: this.updatedAt,
    };
  }

  /** Called when a new Core starts so its fresh session counters are counted from zero. */
  resetSession() {
    this.session = emptyTotals();
  }

  /**
   * @param {object} input
   * @param {{up:number, down:number}} input.session mihomo session totals
   * @param {Array<{up:number, down:number, kind?:string, groups?:string[], node?:string, provider?:string}>} input.connections
   * @param {number} [input.at] sample timestamp (local time decides the day bucket)
   */
  addSample({ session, connections = [], at = this.now() } = {}) {
    const up = toCount(session?.up);
    const down = toCount(session?.down);
    const reset = up < this.session.up || down < this.session.down;
    const delta = reset ? { up, down } : { up: up - this.session.up, down: down - this.session.down };
    this.session = { up, down };
    const list = Array.isArray(connections) ? connections : [];
    if (!delta.up && !delta.down && !list.some(item => toCount(item?.up) || toCount(item?.down))) return false;

    this.cumulative.up += delta.up;
    this.cumulative.down += delta.down;
    const key = localDateKey(at);
    const day = this.days.get(key) || emptyDay();
    day.up += delta.up;
    day.down += delta.down;
    for (const item of list) {
      const itemUp = toCount(item?.up);
      const itemDown = toCount(item?.down);
      if (!itemUp && !itemDown) continue;
      if (item?.kind === 'proxy') {
        day.proxyUp += itemUp;
        day.proxyDown += itemDown;
      } else {
        day.directUp += itemUp;
        day.directDown += itemDown;
      }
      addEntity(this.groups, item?.groups, itemUp, itemDown);
      addEntity(this.nodes, item?.node, itemUp, itemDown);
      addEntity(this.providers, item?.provider, itemUp, itemDown);
    }
    this.days.set(key, day);
    this.prune(at);
    this.pruneEntities();
    this.updatedAt = new Date(at).toISOString();
    return true;
  }

  summary() {
    const at = this.now();
    const todayKey = localDateKey(at);
    const monthPrefix = todayKey.slice(0, 7);
    const todayDay = this.days.get(todayKey) || emptyDay();
    const yesterday = this.days.get(localDateKey(addDays(startOfLocalDay(at), -1))) || emptyDay();
    const month = emptyDay();
    for (const [key, day] of this.days) if (key.startsWith(monthPrefix)) addDay(month, day);
    return {
      cumulative: { ...this.cumulative },
      distribution: {
        today: distribution(todayDay, yesterday),
        month: distribution(month, this.previousMonthToDate(at)),
      },
      heatmap: this.heatmap(at),
      lists: {
        providers: ranked(this.providers, TOP_LIMIT),
        groups: ranked(this.groups, TOP_LIMIT),
        nodes: ranked(this.nodes, TOP_LIMIT),
      },
      updatedAt: this.updatedAt,
    };
  }

  /** Sum of last month's buckets up to the same day-of-month as `at` (月末则取满月). */
  previousMonthToDate(at) {
    const date = new Date(startOfLocalDay(at));
    const previous = new Date(date.getFullYear(), date.getMonth() - 1, 1);
    const prefix = `${previous.getFullYear()}-${pad(previous.getMonth() + 1)}`;
    const lastDay = new Date(date.getFullYear(), date.getMonth(), 0).getDate();
    const limit = Math.min(date.getDate(), lastDay);
    const result = emptyDay();
    for (const [key, day] of this.days) {
      if (!key.startsWith(prefix)) continue;
      if (Number(key.slice(8, 10)) > limit) continue;
      addDay(result, day);
    }
    return result;
  }

  heatmap(at) {
    const today = startOfLocalDay(at);
    const windowStart = addDays(today, -(HEATMAP_DAYS - 1));
    const gridStart = startOfWeek(windowStart);
    const gridEnd = endOfWeek(today);
    const cells = [];
    const months = [];
    let weeks = 0;
    let previousMonth = -1;
    for (let weekStart = gridStart; weekStart <= gridEnd; weekStart = addDays(weekStart, 7)) {
      const week = weeks;
      for (let index = 0; index < 7; index += 1) {
        const date = addDays(weekStart, index);
        if (date < windowStart || date > today) {
          cells.push(null);
        } else {
          const key = localDateKey(date);
          const day = this.days.get(key) || emptyDay();
          cells.push({
            date: key,
            up: day.up,
            down: day.down,
            total: day.up + day.down,
            proxyUp: day.proxyUp,
            proxyDown: day.proxyDown,
            proxyTotal: day.proxyUp + day.proxyDown,
            directUp: day.directUp,
            directDown: day.directDown,
            directTotal: day.directUp + day.directDown,
          });
        }
        if (index === 0) {
          const month = new Date(date).getMonth();
          if (month !== previousMonth) {
            months.push({ label: `${month + 1}月`, week });
            previousMonth = month;
          }
        }
      }
      weeks += 1;
    }
    const scopes = {
      all: { total: 0, activeDays: 0 },
      proxy: { total: 0, activeDays: 0 },
      direct: { total: 0, activeDays: 0 },
    };
    for (const cell of cells) {
      if (!cell) continue;
      scopes.all.total += cell.total;
      if (cell.total > 0) scopes.all.activeDays += 1;
      scopes.proxy.total += cell.proxyTotal;
      if (cell.proxyTotal > 0) scopes.proxy.activeDays += 1;
      scopes.direct.total += cell.directTotal;
      if (cell.directTotal > 0) scopes.direct.activeDays += 1;
    }
    return {
      start: localDateKey(windowStart),
      end: localDateKey(today),
      weeks,
      cells,
      months,
      total: scopes.all.total,
      activeDays: scopes.all.activeDays,
      scopes,
    };
  }

  prune(at) {
    const cutoff = localDateKey(addDays(startOfLocalDay(at), -RETENTION_DAYS));
    for (const key of this.days.keys()) if (key < cutoff) this.days.delete(key);
  }

  pruneEntities() {
    for (const map of [this.groups, this.nodes, this.providers]) {
      if (map.size <= ENTITY_LIMIT) continue;
      const keep = new Set(ranked(map, ENTITY_LIMIT).map(item => item.name));
      for (const name of map.keys()) if (!keep.has(name)) map.delete(name);
    }
  }
}
