// Graph layout, filtering, and route-impact helpers for internal/panel/graph.go data.
import { Graph, layout } from "@dagrejs/dagre";

export const NODE = { width: 220, height: 108 };

export const edgeID = (edge) => `${edge.from} > ${edge.to}`;

const NODESEP = 28;
const CORRIDOR = 36; // half-height clearance around a crossing multi-rank edge

// bezierY approximates the y of a horizontal-tangent Bezier edge at x.
function bezierY(x0, y0, x1, y1, x) {
  const t = Math.max(0, Math.min(1, (x - x0) / (x1 - x0)));
  return y0 + (y1 - y0) * (3 * t * t - 2 * t * t * t);
}

// countCrossings counts edges incident to id (at candidate center cy) that would
// cross any of crossingEdges.
function countCrossings(id, cy, colX, edges, crossingEdges, pos) {
  let count = 0;
  for (const edge of edges) {
    if (edge.from !== id && edge.to !== id) continue;
    const otherId = edge.from === id ? edge.to : edge.from;
    const other = pos.get(otherId);
    if (!other) continue;
    const oy = other.y + NODE.height / 2;
    for (const c of crossingEdges) {
      if (otherId === c.from || otherId === c.to) continue;
      const ca = pos.get(c.from), cb = pos.get(c.to);
      const x0 = ca.x + NODE.width, y0 = ca.y + NODE.height / 2;
      const x1 = cb.x, y1 = cb.y + NODE.height / 2;
      const sideNode = Math.sign(cy - bezierY(x0, y0, x1, y1, colX + NODE.width / 2));
      const sideOther = Math.sign(oy - bezierY(x0, y0, x1, y1, other.x + NODE.width / 2));
      if (sideNode !== 0 && sideOther !== 0 && sideNode !== sideOther) count++;
    }
  }
  return count;
}

// place returns deterministic node positions keyed by node id. Columns crossed
// by multi-rank edges are cleared right-to-left, choosing the side split that
// minimizes edge crossings while keeping symmetric graphs balanced.
export function place({ nodes, edges }) {
  const g = new Graph();
  g.setGraph({ rankdir: "LR", nodesep: NODESEP, edgesep: NODESEP, ranksep: 150 });
  g.setDefaultEdgeLabel(() => ({}));
  for (const node of nodes) g.setNode(node.id, { ...NODE });
  for (const edge of edges) g.setEdge(edge.from, edge.to);
  layout(g);

  const pos = new Map(nodes.map(({ id }) => {
    const { x, y } = g.node(id);
    return [id, { x: x - NODE.width / 2, y: y - NODE.height / 2 }];
  }));

  const cols = new Map();
  for (const { id } of nodes) {
    const { x } = pos.get(id);
    if (!cols.has(x)) cols.set(x, []);
    cols.get(x).push(id);
  }

  for (const colX of [...cols.keys()].sort((a, b) => b - a)) {
    const crossing = edges.filter((edge) => {
      const a = pos.get(edge.from), b = pos.get(edge.to);
      return a && b && a.x < colX && b.x > colX;
    });
    if (crossing.length === 0) continue;

    const raw = crossing.map((edge) => {
      const a = pos.get(edge.from), b = pos.get(edge.to);
      const x0 = a.x + NODE.width, y0 = a.y + NODE.height / 2;
      const x1 = b.x, y1 = b.y + NODE.height / 2;
      const yl = bezierY(x0, y0, x1, y1, colX);
      const yr = bezierY(x0, y0, x1, y1, colX + NODE.width);
      return { lo: Math.min(yl, yr) - CORRIDOR, hi: Math.max(yl, yr) + CORRIDOR };
    });
    raw.sort((a, b) => a.lo - b.lo);
    const corridors = [raw[0]];
    for (let i = 1; i < raw.length; i++) {
      const prev = corridors[corridors.length - 1];
      if (raw[i].lo - prev.hi < NODE.height) prev.hi = Math.max(prev.hi, raw[i].hi);
      else corridors.push(raw[i]);
    }

    const colIds = cols.get(colX).sort((a, b) => pos.get(a).y - pos.get(b).y);
    const overlaps = colIds.some((id) => {
      const { y } = pos.get(id);
      return corridors.some((c) => y < c.hi && y + NODE.height > c.lo);
    });
    if (!overlaps) continue;

    if (corridors.length === 1) {
      const { lo, hi } = corridors[0];
      const origYs = colIds.map((id) => pos.get(id).y);
      let bestK = 0, bestScore = Infinity;
      for (let k = 0; k <= colIds.length; k++) {
        let crossings = 0, disp = 0;
        for (let i = 0; i < colIds.length; i++) {
          const y = i < k
            ? lo - NODE.height - (k - 1 - i) * (NODE.height + NODESEP)
            : hi + (i - k) * (NODE.height + NODESEP);
          crossings += countCrossings(colIds[i], y + NODE.height / 2, colX, edges, crossing, pos);
          disp += Math.abs(y - origYs[i]);
        }
        const imbalance = Math.abs(k - colIds.length / 2);
        const score = crossings * 1e6 + imbalance * 1e3 + disp * 1e-3;
        if (score < bestScore) { bestScore = score; bestK = k; }
      }
      for (let i = 0; i < colIds.length; i++) {
        pos.get(colIds[i]).y = i < bestK
          ? lo - NODE.height - (bestK - 1 - i) * (NODE.height + NODESEP)
          : hi + (i - bestK) * (NODE.height + NODESEP);
      }
      continue;
    }

    const slots = [{ lo: -Infinity, hi: corridors[0].lo, ids: [] }];
    for (let i = 0; i < corridors.length - 1; i++) {
      slots.push({ lo: corridors[i].hi, hi: corridors[i + 1].lo, ids: [] });
    }
    slots.push({ lo: corridors[corridors.length - 1].hi, hi: Infinity, ids: [] });
    for (const id of colIds) {
      const cy = pos.get(id).y + NODE.height / 2;
      let best = 0, bestDist = Infinity;
      for (let i = 0; i < slots.length; i++) {
        const s = slots[i];
        const cap = Number.isFinite(s.hi - s.lo)
          ? Math.floor((s.hi - s.lo + NODESEP) / (NODE.height + NODESEP))
          : Infinity;
        if (s.ids.length >= cap) continue;
        const dist = cy < s.lo ? s.lo - cy : cy > s.hi ? cy - s.hi : 0;
        if (dist < bestDist) { bestDist = dist; best = i; }
      }
      slots[best].ids.push(id);
    }
    for (const { lo, hi, ids } of slots) {
      if (ids.length === 0) continue;
      if (!Number.isFinite(lo)) {
        for (let i = ids.length - 1; i >= 0; i--) {
          pos.get(ids[i]).y = hi - NODE.height - (ids.length - 1 - i) * (NODE.height + NODESEP);
        }
      } else if (!Number.isFinite(hi)) {
        for (let i = 0; i < ids.length; i++) {
          pos.get(ids[i]).y = lo + i * (NODE.height + NODESEP);
        }
      } else {
        const total = ids.length * NODE.height + (ids.length - 1) * NODESEP;
        const start = lo + (hi - lo - total) / 2;
        for (let i = 0; i < ids.length; i++) {
          pos.get(ids[i]).y = start + i * (NODE.height + NODESEP);
        }
      }
    }
  }

  let minY = Infinity;
  for (const p of pos.values()) if (p.y < minY) minY = p.y;
  if (Number.isFinite(minY) && minY !== 0) {
    for (const p of pos.values()) p.y -= minY;
  }
  return pos;
}

// connected returns the ids of a node or edge and all upstream and downstream
// nodes and edges.
export function connected({ edges }, id) {
  const found = new Set([id]);
  const follow = (start, near, far) => {
    const seen = new Set([start]);
    for (const at of seen) {
      found.add(at);
      for (const edge of edges) {
        if (edge[near] !== at) continue;
        found.add(edgeID(edge));
        seen.add(edge[far]);
      }
    }
  };
  const edge = edges.find((e) => edgeID(e) === id);
  follow(edge ? edge.to : id, "from", "to");
  follow(edge ? edge.from : id, "to", "from");
  return found;
}

// boxesBehind returns box names affected by a route from id (boxes in the
// network, or in all networks reaching the service).
export function boxesBehind({ nodes, edges }, id) {
  const seen = new Set([id]);
  for (const at of seen) for (const edge of edges) if (edge.to === at) seen.add(edge.from);
  return nodes.filter((node) => node.kind === "box" && seen.has(node.id)).map((node) => node.name);
}

// routeOf returns the target that the route with that name leads to ("portal:<name>"
// for a portal, or "<service>" for a service), or "".
export function routeOf({ nodes, edges }, from, name) {
  const edge = edges.find((e) => e.kind === "route" && e.from === from && e.names.some((n) => n.name === name));
  if (!edge) return "";
  const node = nodes.find((n) => n.id === edge.to);
  if (!node) return "";
  return node.kind === "portal" ? `portal:${node.name}` : node.name;
}

// effects computes side effects of route changes. from in each change is the id of
// the network, service, or portal that has the route.
//   breaks   router restarts because the first route to a direct exit was added
//            or the last one was removed
//   cut      networks losing their last route (and their router link)
//   restart  running boxes on networks gaining their first route, which need a
//            restart to pick up their gateway and resolver
export function effects({ nodes, edges }, changes, { exitChanged = false } = {}) {
  const id = (ref) => {
    if (!ref) return undefined;
    if (ref.startsWith("portal:")) {
      const name = ref.slice("portal:".length);
      return nodes.find((n) => n.kind === "portal" && n.name === name)?.id;
    }
    return nodes.find((n) => n.kind === "service" && n.name === ref)?.id;
  };
  // count returns the number of matching routes before and after changes.
  const count = (match) => {
    const before = edges.filter((e) => e.kind === "route" && match(e.from, e.to)).reduce((n, e) => n + e.names.length, 0);
    return [before, changes.reduce((n, c) => n + (c.to && match(c.from, id(c.to)) ? 1 : 0) - (c.was && match(c.from, id(c.was)) ? 1 : 0), before)];
  };
  const networks = nodes.filter((n) => n.kind === "network").map(({ id, name }) => {
    const [before, after] = count((from) => from === id);
    const boxes = edges.filter((e) => e.kind === "member" && e.to === id).map((e) => nodes.find((n) => n.id === e.from));
    return { name, boxes, first: !before && after, last: before && !after };
  });
  return {
    breaks: exitChanged || nodes.some((n) => {
      const [before, after] = count((_, to) => to === n.id);
      return n.direct && !before !== !after;
    }),
    cut: networks.filter((n) => n.last && n.boxes.length > 0).map((n) => n.name),
    restart: networks.filter((n) => n.first).flatMap((n) => n.boxes).filter((n) => n.actions?.includes("restart")).map((n) => n.name),
  };
}

// fullName formats an object or secret name for tenant, matching conf.FullName.
export const fullName = (name, tenant) => (tenant === "default" ? name : `${name}.${tenant}`);

// ownName strips the tenant suffix.
export const ownName = (full) => full.split(".")[0];

// namesIn parses user-entered DNS names into normalized route names.
export const namesIn = (text) => [...new Set(text.toLowerCase().split(/[\s,]+/).map((name) => name.replace(/\.$/, "")).filter(Boolean))];

// matches returns ids of nodes matching all search terms in their fields or
// edge names.
export function matches({ nodes, edges }, search) {
  const words = search.toLowerCase().split(/\s+/).filter(Boolean);
  const text = (node) => [
    node.kind, node.name, node.detail, node.status, ...(node.problems ?? []),
    ...(node.settings ?? []).map((s) => `${s.key}=${s.value}`),
    ...edges.filter((e) => e.from === node.id || e.to === node.id).flatMap((e) => (e.names ?? []).map((n) => n.name)),
  ].join(" ").toLowerCase();
  return new Set(nodes.filter((node) => words.every((word) => text(node).includes(word))).map((node) => node.id));
}

// problems lists every problem with the id of the node or edge that has it.
export const problems = ({ nodes, edges, problems: general = [] }) => [
  ...general.map((text) => ({ text })),
  ...nodes.flatMap((node) => (node.problems ?? []).map((text) => ({ id: node.id, label: `${node.kind} ${node.name}`, text }))),
  ...edges.flatMap((edge) => (edge.problems ?? []).map((text) => ({ id: edgeID(edge), label: `port of ${nodes.find((n) => n.id === edge.to).name}`, text }))),
];
