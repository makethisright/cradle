import "./globals.js";
import "cy";
import { createContext, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { Controls, Handle, MarkerType, Position, ReactFlow, useConnection } from "@xyflow/react";
import "@xyflow/react/dist/base.css";
import "./panel.css";
import { NODE, boxesBehind, connected, edgeID, effects, fullName, matches, namesIn, ownName, place, problems, routeOf } from "./graph.js";
import { TerminalPanel } from "./terminal.jsx";

const { Addon, Badge, Button, Checkbox, Field, Icon, Input, InputGroup, Loader, Menu, Metric, Modal, Notice, Panel: Box, Select, StatusBar, Table, Tabs } = window.Cy;

const PATH = "/__cradle/panel";
const POLL = 5000;
const KINDS = [
  { kind: "endpoint", title: "Endpoints", icon: "external" },
  { kind: "box", title: "Boxes", icon: "terminal" },
  { kind: "network", title: "Networks", icon: "layers" },
  { kind: "portal", title: "Portals", icon: "layers" },
  { kind: "service", title: "Services", icon: "settings" },
  { kind: "missing", title: "Hosts without a route", icon: "alert" },
];
const iconOf = (kind) => KINDS.find((k) => k.kind === kind).icon;

// The embedded fonts only include ASCII, so keep UI text ASCII-only.
const describe = (node) => [node.status, node.detail].filter(Boolean).join(" / ");

const ENDED = "Your session for this panel has ended. Reload the page to sign in.";

// post sends an action request. Handler errors include the HTTP status as error.code.
async function post(path, body) {
  const answer = await fetch(PATH + path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body ?? {}) });
  if (answer.ok) return;
  if (answer.status === 401 || answer.status === 403) throw new Error(ENDED);
  const text = await answer.json().then((a) => a.error, () => null);
  throw text === null ? new Error("The daemon didn't respond.") : Object.assign(new Error(text), { code: answer.status });
}

// useGraph polls the tenant graph while the page is visible, and on reload. It
// keeps the previous graph on error and skips updates when the response is unchanged.
function useGraph(tenant) {
  const [state, setState] = useState({});
  const reload = useRef(null);
  useEffect(() => {
    let timer, last, request;
    const stop = () => {
      clearTimeout(timer);
      request?.abort();
    };
    const load = async () => {
      stop();
      if (document.hidden) return;
      const { signal } = request = new AbortController();
      let again = true;
      try {
        const answer = await fetch(`${PATH}/graph?${new URLSearchParams({ tenant })}`, { signal });
        if (answer.status === 401 || answer.status === 403) {
          again = false;
          throw new Error(ENDED);
        }
        const text = await answer.text();
        if (signal.aborted) return;
        if (!answer.ok) throw new Error(answer.status === 404 ? "Tenant not found or access denied." : "The daemon didn't respond.");
        const graph = text === last ? null : JSON.parse(text);
        setState((old) => ({ graph: graph ?? old.graph, at: new Date() }));
        last = text;
      } catch (error) {
        if (signal.aborted) return;
        setState((old) => ({ ...old, error: error.message }));
      }
      if (again) timer = setTimeout(load, POLL);
    };
    reload.current = load;
    setState({});
    load();
    document.addEventListener("visibilitychange", load);
    return () => {
      stop();
      document.removeEventListener("visibilitychange", load);
    };
  }, [tenant]);
  return { ...state, reload: () => reload.current() };
}

// View holds the graph, search and selection state, highlight set, and action/dialog callbacks.
const View = createContext(null);

const portText = (n) => (n.port ? `${n.name} :${n.port}${n.public ? " public" : ""}` : n.name);

function edgeLabel(edge) {
  if (edge.kind === "missing") return "no route";
  const names = (edge.names ?? []).map(portText);
  if (names.length === 0) return undefined;
  const first = names[0].length > 24 ? `${names[0].slice(0, 21)}...` : names[0]; // it has to fit between two nodes
  return names.length > 1 ? `${first} +${names.length - 1}` : first;
}

const formatBytes = (n) => {
  if (!n) return "0B";
  const units = ["B", "K", "M", "G", "T"];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
  return `${v >= 10 || i === 0 ? Math.round(v) : v.toFixed(1)}${units[i]}`;
};

const pctOf = (used, total) => (total > 0 ? Math.min(100, Math.max(0, Math.round((used / total) * 100))) : 0);
const metricTone = (pct) => (pct >= 90 ? "alert" : pct >= 70 ? "caution" : "accent");

// memBreakdown splits a box's memory like htop does. Used is what nothing else
// accounts for. Shared (tmpfs) can't be reclaimed, so like in htop it counts
// towards the total in use. The balloon is memory the host took back while the
// box was idle. Guests that report no breakdown only have used.
function memBreakdown(m) {
  const total = m.mem_total ?? 0;
  const avail = m.mem_available ?? 0;
  const detailed = !!(m.mem_free || m.mem_cached);
  let left = total;
  const take = (bytes) => {
    const taken = Math.min(left, Math.max(0, bytes));
    left -= taken;
    return taken;
  };
  const free = take(detailed ? m.mem_free ?? 0 : avail);
  const balloon = take(m.mem_balloon ?? 0);
  const shared = take(m.mem_shmem ?? 0);
  const buffers = take(m.mem_buffers ?? 0);
  const cache = take((m.mem_cached ?? 0) - (m.mem_shmem ?? 0) + (m.mem_sreclaimable ?? 0));
  const inUse = left + shared;
  const pct = pctOf(inUse, total);
  const parts = [
    { key: "used", label: "Used", bytes: left },
    { key: "shared", label: "Shared", bytes: shared },
    { key: "buffers", label: "Buffers", bytes: buffers },
    { key: "cache", label: "Cache", bytes: cache },
    { key: "balloon", label: "Balloon", bytes: balloon },
    { key: "free", label: "Free", bytes: free },
  ].filter((p) => p.bytes > 0);
  return { total, avail, inUse, detailed, parts, pct, tone: metricTone(pct) };
}

const memTitle = (mem) => [
  `Memory ${formatBytes(mem.inUse)} / ${formatBytes(mem.total)}`,
  ...(mem.detailed ? mem.parts.map((p) => `${p.label} ${formatBytes(p.bytes)}${p.key === "balloon" ? " (returned to the host until the box needs it)" : ""}`) : []),
  `Available ${formatBytes(mem.avail)}`,
].join("\n");

function MemBar({ mem, compact = false }) {
  return (
    <span className={`seg-bar${compact ? " seg-bar--compact" : ""}`} aria-hidden="true">
      {mem.parts.filter((p) => p.key !== "free").map((p) => (
        <span key={p.key} className={`seg-bar__${p.key}`} style={{ width: `${(p.bytes / mem.total) * 100}%` }} />
      ))}
    </span>
  );
}

// boxMetrics summarizes live metrics for a box node.
function boxMetrics(node) {
  const m = node.metrics;
  if (!m) return null;
  const cpus = Math.max(1, Number(node.settings?.find((s) => s.key === "CPU")?.value) || 1);
  const load1 = m.load?.[0] ?? 0;
  const loadPct = Math.min(100, Math.round((load1 / cpus) * 100));
  const mem = memBreakdown(m);
  const disks = Object.entries(m.disks ?? {})
    .sort(([a], [b]) => (a === "root" ? -1 : b === "root" ? 1 : a.localeCompare(b)))
    .map(([name, d]) => {
      const used = Math.max(0, (d.size ?? 0) - (d.free ?? 0));
      const pct = pctOf(used, d.size ?? 0);
      return { name, used, size: d.size ?? 0, pct, tone: metricTone(pct) };
    });
  return {
    load: { value: load1.toFixed(2), all: (m.load ?? []).map((x) => x.toFixed(2)).join(" / "), pct: loadPct, tone: metricTone(loadPct) },
    mem,
    disks,
    root: disks.find((d) => d.name === "root"),
  };
}

function GraphNode({ data: node }) {
  const { selected, lit, select } = useContext(View);
  const connecting = useConnection((c) => c.inProgress);
  const canRoute = node.actions?.includes("route");
  const m = boxMetrics(node);
  const state = [
    "node", `node--${node.kind}`, node.problems && "node--problem",
    selected === node.id && "node--selected", !lit.has(node.id) && "node--dim",
  ].filter(Boolean).join(" ");
  return (
    <>
      <Handle type="target" position={Position.Left} isConnectable={!!node.route} isConnectableStart={false} className={connecting && node.route ? "drop" : undefined} />
      <button type="button" className={state} aria-pressed={selected === node.id} onClick={() => select(node.id)}>
        <span className="node__kind cy-mark">
          <Icon name={iconOf(node.kind)} /> {node.kind}
          {node.problems ? <Badge tone="alert">Problem</Badge> : null}
          {node.kind === "portal" && node.portal?.undecided > 0 ? <Badge tone="caution">{node.portal.undecided} new</Badge> : null}
        </span>
        <span className="node__name">{node.name}</span>
        <span className="node__detail">
          {node.kind === "portal" && node.portal
            ? `${describe(node)} / ${node.portal.allowed} allow, ${node.portal.denied} deny`
            : describe(node)}
        </span>
        {m ? (
          <span className="node__metrics">
            <span className={`node__stat node__stat--${m.load.tone}`} title={`Load ${m.load.all}`}>
              <span className="node__stat-row"><span>LD</span><strong>{m.load.value}</strong></span>
              <span className="node__stat-bar"><span style={{ width: `${m.load.pct}%` }} /></span>
            </span>
            <span className={`node__stat node__stat--${m.mem.tone}`} title={memTitle(m.mem)}>
              <span className="node__stat-row"><span>MEM</span><strong>{m.mem.pct}%</strong></span>
              <MemBar mem={m.mem} compact />
            </span>
            {m.root ? (
              <span className={`node__stat node__stat--${m.root.tone}`} title={`Disk ${formatBytes(m.root.used)} / ${formatBytes(m.root.size)}`}>
                <span className="node__stat-row"><span>DSK</span><strong>{m.root.pct}%</strong></span>
                <span className="node__stat-bar"><span style={{ width: `${m.root.pct}%` }} /></span>
              </span>
            ) : null}
          </span>
        ) : null}
      </button>
      <Handle type="source" position={Position.Right} isConnectable={canRoute} className={canRoute ? "handle" : undefined} title={canRoute ? "Drag to a service to add a route" : undefined} />
    </>
  );
}
const nodeTypes = { cradle: GraphNode };

const actionLabel = (action) => (action === "route" ? "Add route" : `${action[0].toUpperCase()}${action.slice(1)}`);

// ActionIcon renders a cy Icon or a matching 16x16 geometric stroke glyph.
function ActionIcon({ name }) {
  if (name === "remove") return <Icon name="trash" size={14} />;
  if (name === "route") return <Icon name="plus" size={14} />;
  if (name === "shell") return <Icon name="terminal" size={14} />;
  const paths = {
    start: <polygon points="6,4 18,12 6,20" />,
    stop: <rect x="6" y="6" width="12" height="12" />,
    restart: <><path d="M20 12a8 8 0 1 1-2.3-5.6" /><polyline points="20,4 20,9 15,9" /></>,
    edit: <><path d="M16.5 3.5l4 4L8 20H4v-4L16.5 3.5z" /></>,
  };
  return (
    <svg className="cy-icon" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="square" strokeLinejoin="miter" aria-hidden="true">
      {paths[name]}
    </svg>
  );
}

// takesKeys reports whether a key belongs to a field, a dialog, a terminal, or an open menu,
// and is no shortcut of the page.
const takesKeys = (e) => e.metaKey || e.ctrlKey || e.altKey || !!document.activeElement?.closest("input, textarea, .tty")
  || !!document.querySelector("[role=dialog], [role=menu], [role=combobox][aria-expanded=true]");

// ContextMenu shows menu at its x and y. Closing it moves the focus back to menu.from.
function ContextMenu({ menu, close }) {
  const ref = useRef(null);
  useLayoutEffect(() => {
    if (!menu) return;
    const { width, height } = ref.current.getBoundingClientRect();
    ref.current.style.left = `${Math.max(8, Math.min(menu.x, window.innerWidth - width - 8))}px`;
    ref.current.style.top = `${Math.max(8, Math.min(menu.y, window.innerHeight - height - 8))}px`;
    const items = () => [...ref.current.querySelectorAll("[role=menuitem]")];
    const frame = requestAnimationFrame(() => items()[0]?.focus()); // after Details, which takes the focus
    const onDown = (e) => { if (!ref.current?.contains(e.target)) close(); };
    const onKey = (e) => {
      const all = items();
      const at = all.indexOf(document.activeElement);
      const next = { ArrowDown: (at + 1) % all.length, ArrowUp: (at <= 0 ? all.length : at) - 1, Home: 0, End: all.length - 1 }[e.key];
      if (next !== undefined) all[next].focus();
      else if (e.key === "Escape" || e.key === "Tab") {
        close();
        menu.from?.focus();
      } else return;
      e.preventDefault();
      e.stopImmediatePropagation();
    };
    window.addEventListener("pointerdown", onDown, true);
    window.addEventListener("keydown", onKey, true);
    return () => {
      cancelAnimationFrame(frame);
      window.removeEventListener("pointerdown", onDown, true);
      window.removeEventListener("keydown", onKey, true);
    };
  }, [menu]);
  if (!menu) return null;
  return (
    <div ref={ref} className="context-menu" role="menu" aria-label={menu.title}>
      <div className="context-menu__title cy-mark">{menu.title}</div>
      {menu.items.map((item, i) => (
        item.divider ? <div key={`d-${i}`} className="context-menu__divider" role="separator" /> : (
          <button
            key={item.label} type="button" role="menuitem" tabIndex={-1}
            className={`context-menu__item${item.danger ? " context-menu__item--danger" : ""}`}
            onClick={() => { close(); menu.from?.focus(); item.onSelect(); }}
          >
            {item.label}
          </button>
        )
      ))}
    </div>
  );
}

function Flow() {
  const { graph, selected, lit, select, open, runAction, name } = useContext(View);
  const [nodes, setNodes] = useState([]);
  const [menu, setMenu] = useState(null);
  const flowRef = useRef(null);

  useEffect(() => {
    const at = place(graph);
    setNodes((old) => graph.nodes.map((node) => {
      const was = old.find((n) => n.id === node.id);
      return {
        id: node.id, type: "cradle", data: node, ...NODE, measured: was?.measured,
        moved: was?.moved, position: was?.moved ? was.position : at.get(node.id),
      };
    }));
  }, [graph]);

  useEffect(() => {
    const onKey = (e) => {
      if (e.key !== "f" || takesKeys(e)) return;
      e.preventDefault();
      flowRef.current?.fitView({ padding: "40px", maxZoom: 1, duration: 200 });
    };
    window.addEventListener("keydown", onKey, true); // before an open menu closes
    return () => window.removeEventListener("keydown", onKey, true);
  }, []);

  const resetLayout = () => {
    const at = place(graph);
    setNodes((old) => old.map((n) => ({ ...n, moved: false, position: at.get(n.id) ?? n.position })));
    requestAnimationFrame(() => flowRef.current?.fitView({ padding: "40px", maxZoom: 1, duration: 200 }));
  };

  const onNodeContextMenu = (event, rfNode) => {
    event.preventDefault();
    const node = rfNode.data;
    select(node.id);
    const items = [];
    const actions = node.actions ?? [];
    if (node.kind === "box" && node.status === "running") {
      items.push({ label: "Shell", onSelect: () => runAction(node, "shell") });
    }
    for (const action of actions.filter((a) => a !== "remove")) {
      items.push({ label: actionLabel(action), onSelect: () => runAction(node, action) });
    }
    if (actions.includes("remove")) {
      if (items.length) items.push({ divider: true });
      items.push({ label: "Remove", danger: true, onSelect: () => runAction(node, "remove") });
    }
    if (items.length === 0) items.push({ label: "Inspect", onSelect: () => select(node.id) });
    setMenu({ x: event.clientX, y: event.clientY, from: document.activeElement, title: `${node.kind} ${node.name}`, items });
  };

  const onEdgeContextMenu = (event, rfEdge) => {
    event.preventDefault();
    const edge = graph.edges.find((e) => edgeID(e) === rfEdge.id);
    if (!edge) return;
    select(rfEdge.id);
    const items = [];
    if (edge.kind === "route") {
      items.push({ label: "Add route", onSelect: () => open(RouteDialog, { from: edge.from, to: edge.to }) });
      if (edge.names?.length) {
        items.push({ divider: true });
        for (const n of edge.names) {
          items.push({ label: `Remove ${n.name}`, danger: true, onSelect: () => open(RouteDialog, { from: edge.from, remove: n.name }) });
        }
      }
    } else {
      items.push({ label: "Inspect", onSelect: () => select(rfEdge.id) });
    }
    setMenu({ x: event.clientX, y: event.clientY, from: document.activeElement, title: `${name(edge.from)} to ${name(edge.to)}`, items });
  };

  const onPaneContextMenu = (event) => {
    event.preventDefault();
    const items = [
      { label: "New box", onSelect: () => open(BoxDialog, {}) },
      { label: "New portal", onSelect: () => open(PortalDialog, {}) },
      ...(graph.types ? [{ label: "New service", onSelect: () => open(ServiceDialog, {}) }] : []),
      { divider: true },
      { label: "Fit view", onSelect: () => flowRef.current?.fitView({ padding: "40px", maxZoom: 1, duration: 200 }) },
      { label: "Reset layout", onSelect: resetLayout },
    ];
    setMenu({ x: event.clientX, y: event.clientY, from: document.activeElement, title: "Graph", items });
  };

  const edges = graph.edges.map((edge) => {
    const id = edgeID(edge);
    return {
      id, source: edge.from, target: edge.to, label: edgeLabel(edge),
      className: [
        "edge", `edge--${edge.kind}`, edge.problems && "edge--problem",
        edge.names?.some((n) => n.name === "default") && "edge--default", edge.names?.some((n) => n.public) && "edge--public",
        selected === id && "edge--selected", !lit.has(id) && "edge--dim",
      ].filter(Boolean).join(" "),
      markerEnd: edge.kind === "member" ? undefined : { type: MarkerType.ArrowClosed, color: "var(--line-strong)" },
    };
  });
  if (nodes.length === 0) return null; // or it would fit an empty view
  return (
    <>
      <ReactFlow
        onInit={(instance) => { flowRef.current = instance; }}
        nodes={nodes} edges={edges} nodeTypes={nodeTypes}
        onNodesChange={(changes) => setNodes((old) => changes.applyTo(old))}
        onNodeDragStop={(_, dragged) => setNodes((old) => old.map((n) => (n.id === dragged.id ? { ...n, moved: true } : n)))}
        onEdgeClick={(_, edge) => { setMenu(null); select(edge.id); }}
        onPaneClick={() => { setMenu(null); select(null); }}
        onMoveStart={() => setMenu(null)}
        onNodeContextMenu={onNodeContextMenu}
        onEdgeContextMenu={onEdgeContextMenu}
        onPaneContextMenu={onPaneContextMenu}
        onConnect={({ source, target }) => open(RouteDialog, { from: source, to: target })} isValidConnection={({ source, target }) => source !== target}
        connectionRadius={40} connectOnClick={false}
        nodesFocusable={false} edgesFocusable={false} elementsSelectable={false} deleteKeyCode={null}
        fitView fitViewOptions={{ padding: "40px", maxZoom: 1 }} minZoom={0.1} maxZoom={2}
      >
        <Controls showInteractive={false} />
      </ReactFlow>
      <ContextMenu menu={menu} close={() => setMenu(null)} />
    </>
  );
}

const Link = ({ id, children }) => {
  const { select } = useContext(View);
  return <button type="button" className="link" onClick={() => select(id)}>{children}</button>;
};

const Names = ({ edge }) => {
  const { open } = useContext(View);
  if (!edge.names?.length) return null;
  return (
    <ul className="names">
      {edge.names.map((n) => (
        <li key={n.name}>
          <span className="names__label">
            <code>{n.url ? <a href={n.url} target="_blank" rel="noreferrer">{n.url}</a> : n.name}</code>
            {n.port ? ` ${n.name}, port ${n.port}` : null}
            {n.public ? <> <Badge tone="caution">Public</Badge></> : null}
          </span>
          {edge.kind === "route" ? (
            <Button size="xs" variant="ghost" className="icon-btn remove" title={`Remove ${n.name}`} aria-label={`Remove ${n.name}`} onClick={() => open(RouteDialog, { from: edge.from, remove: n.name })}>
              <ActionIcon name="remove" />
            </Button>
          ) : null}
        </li>
      ))}
    </ul>
  );
};

// Actions renders the available action icon buttons for a node.
function Actions({ node }) {
  const { runAction } = useContext(View);
  const actions = node.kind === "box" && node.status === "running" && node.actions ? ["shell", ...node.actions] : node.actions;
  return actions ? (
    <div className="actions">
      {actions.map((action) => {
        const label = actionLabel(action);
        return (
          <Button
            key={action} size="s" variant="secondary"
            className={`icon-btn${action === "remove" ? " remove" : ""}`}
            title={label} aria-label={label}
            onClick={() => runAction(node, action)}
          >
            <ActionIcon name={action} /><span className="icon-btn__label">{label}</span>
          </Button>
        );
      })}
    </div>
  ) : null;
}

// Dialog confirms a change and calls send. On 400 errors it stays open and
// shows the error; otherwise saved receives the error or returned message.
function Dialog({ title, code, button = "Save", danger, disabled, send, close, saved, children }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState();
  const cancel = () => { if (!busy) close(); };
  const save = async (event) => {
    event.preventDefault();
    if (busy) return;
    setBusy(true);
    try {
      saved(null, await send());
    } catch (failure) {
      if (failure.code !== 400) return saved(failure); // change may be saved, or graph is stale
      setError(failure.message);
      setBusy(false);
    }
  };
  return (
    <Modal
      open onClose={cancel} size="m" tone={danger ? "danger" : "default"} title={title} code={code}
      footer={(
        <>
          <Button onClick={cancel} disabled={busy} data-autofocus={button === "Remove" ? "" : undefined}>Cancel</Button>
          <Button type="submit" form="dialog" variant={danger ? "danger" : "primary"} disabled={busy || disabled}>{button}</Button>
        </>
      )}
    >
      <form id="dialog" className="form" onSubmit={save}>
        {children}
        {error ? <Notice tone="alert" label="Refused">{error}</Notice> : null}
      </form>
    </Modal>
  );
}

// Effects shows how route changes affect open connections and running boxes.
const Effects = ({ of: { breaks, cut, restart } }) => (
  <>
    {breaks ? <Notice tone="caution">This restarts the tenant's router and breaks open connections for all its boxes.</Notice> : null}
    {cut.length && !breaks ? <Notice tone="caution">This removes the last route for network <code>{cut.join(", ")}</code> and breaks open connections for its boxes.</Notice> : null}
    {restart.length ? <Notice tone="caution"><code>{restart.join(", ")}</code> must restart to apply this change.</Notice> : null}
  </>
);
const restartText = ({ restart }) => (restart.length ? ` Restart ${restart.join(", ")} to apply this change.` : "");

// RouteDialog adds or removes routes for a network, service, or portal, keeping
// the graph snapshot it opened with for conflict checks.
function RouteDialog({ graph, from, to: target, remove, ...dialog }) {
  const client = graph.nodes.find((n) => n.id === from);
  const targets = graph.nodes.filter((n) => {
    if (!n.route || n.id === from) return false;
    if (client.kind === "portal") return n.kind === "service" && n.route === "default";
    return n.kind === "service" || n.kind === "portal";
  });
  const [to, setTo] = useState(target ?? targets[0]?.id);
  const [text, setText] = useState(null); // null: the target's own name
  const [sure, setSure] = useState(false);
  const dest = targets.find((n) => n.id === to);
  const targetVal = (n) => (n ? (n.kind === "portal" ? `portal:${n.name}` : n.name) : "");
  const typed = text ?? (dest && routeOf(graph, from, dest.route) !== targetVal(dest) ? dest.route : "");
  const names = remove ? [remove] : dest ? (dest.kind === "portal" || client.kind === "portal" ? ["default"] : namesIn(typed)) : [];
  const changes = names
    .map((name) => ({ name, was: routeOf(graph, from, name), to: remove ? "" : targetVal(dest) }))
    .filter((c) => c.was !== c.to);
  const boxes = boxesBehind(graph, from);
  const does = effects(graph, changes.map((c) => ({ ...c, from })));
  const risky = changes.some((c) => c.name === "default" && c.was);
  const send = async () => {
    await post("/routes", { from, changes });
    return does.restart.length ? `Saved.${restartText(does)}` : "";
  };
  const effect = ({ name, was, to: next }) => {
    if (next) return was ? `moves from ${was} to ${next}` : `leads to ${next}`;
    if (name === "default") return "Everything without a route of its own can no longer be reached.";
    const fallback = name.endsWith(`.${ZONE}`) ? "" : routeOf(graph, from, "default"); // those need a route of their own
    return fallback ? `goes through ${fallback} instead, by the default route` : "can no longer be reached";
  };
  return (
    <Dialog
      {...dialog} send={send} title={remove ? "Remove route" : "Add route"} code={`From ${client.kind} ${client.name}`}
      button={remove ? "Remove" : "Save"} danger={remove || risky} disabled={changes.length === 0 || (risky && !sure)}
    >
      {remove ? null : (
        <>
          <Select label={client.kind === "portal" ? "To exit service" : "To target"} value={to} onChange={(id) => { setTo(id); setSure(false); }} options={targets.map(serviceOption)} />
          {dest?.kind === "portal" || client.kind === "portal" ? null : (
            <Field
              label="Names" value={typed} onChange={(e) => { setText(e.target.value); setSure(false); }} data-autofocus="" {...plain}
              placeholder="example.com, default"
            />
          )}
        </>
      )}
      {changes.length ? (
        <ul>{changes.map((c) => <li key={c.name}>{c.name === "default" && !c.to ? null : <><code>{c.name}</code>{" "}</>}{effect(c)}</li>)}</ul>
      ) : <p>{names.length ? "These routes exist already." : "Enter a name."}</p>}
      <p>{boxes.length ? <>This applies to {boxes.length === 1 ? "box" : "boxes"} <code>{boxes.join(", ")}</code>.</> : "No box uses this yet."}{does.breaks || does.cut.length ? null : " Open connections stay open."}</p>
      <Effects of={does} />
      {risky ? <Checkbox label="Change where all other traffic goes" checked={sure} onChange={setSure} /> : null}
    </Dialog>
  );
}

const ZONE = "cyac.internal";
const plain = { spellCheck: false, autoCapitalize: "none", autoComplete: "off" };
const serviceOption = (n) => ({ value: n.id, label: n.kind === "portal" ? `portal:${n.name}` : n.name, code: n.detail });

function PortalDialog({ graph, ...dialog }) {
  const { tenant } = graph;
  const exits = graph.nodes.filter((n) => n.kind === "service" && n.route === "default");
  const [name, setName] = useState("");
  const [mode, setMode] = useState("audit");
  const [via, setVia] = useState(exits.find((n) => n.direct)?.name ?? exits[0]?.name ?? "");
  const send = async () => {
    await post("/portals", { tenant, name: name.trim(), mode, via });
    return `Created portal ${name.trim()}.`;
  };
  return (
    <Dialog {...dialog} send={send} title="New portal" code={`Tenant ${tenant}`} disabled={!name.trim()}>
      <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required" placeholder="web-egress" />
      <Select
        label="Mode" value={mode} onChange={setMode}
        options={[
          { value: "audit", label: "Audit (permissive)", code: "log unmatched traffic" },
          { value: "enforce", label: "Enforce (default-deny)", code: "block unmatched traffic" },
        ]}
      />
      <Select
        label="Exit service" value={via} onChange={setVia}
        options={[{ value: "", label: "None yet (fail closed)" }, ...exits.map((n) => ({ value: n.name, label: n.name, code: n.detail }))]}
      />
    </Dialog>
  );
}

function RemovePortal({ graph, node, ...dialog }) {
  const { name } = useContext(View);
  const clients = graph.edges.filter((e) => e.kind === "route" && e.to === node.id);
  const send = async () => {
    await post(`/portals/${encodeURIComponent(node.id.split(":")[1])}/remove`);
    return `Removed portal ${node.name}.`;
  };
  return (
    <Dialog {...dialog} send={send} title="Remove portal" code={`Portal ${node.name}`} button="Remove" danger disabled={clients.length > 0}>
      {clients.length
        ? <p>Remove routes to this portal first (from <code>{clients.map((e) => name(e.from)).join(", ")}</code>).</p>
        : <p>Deletes this portal, its rules, and its observed traffic. Its audit log is retained.</p>}
    </Dialog>
  );
}

// parentWildcard returns "*.<parent>" if domain has >= 3 labels.
function parentWildcard(domain) {
  const parts = domain.split(".");
  return parts.length >= 3 ? `*.${parts.slice(1).join(".")}` : "";
}

function PortalPolicy({ node }) {
  const { reload } = useContext(View);
  const full = node.id.split(":")[1];
  const encoded = encodeURIComponent(full);
  const mode = node.detail === "enforce" ? "enforce" : "audit";
  const [tab, setTab] = useState("undecided");
  const [search, setSearch] = useState("");
  const [pattern, setPattern] = useState("");
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [data, setData] = useState({ observed: null, rules: [], audit: [] });

  const refresh = async () => {
    try {
      const q = new URLSearchParams({ limit: "200" });
      if (search.trim()) q.set("search", search.trim());
      if (tab === "undecided") {
        q.set("kind", "domain");
        q.set("status", "undecided");
      } else if (tab === "ips") {
        q.set("kind", "ip");
      }
      const [obsRes, rulesRes, auditRes] = await Promise.all([
        fetch(`${PATH}/portals/${encoded}/observed?${q}`),
        fetch(`${PATH}/portals/${encoded}/rules`),
        fetch(`${PATH}/portals/${encoded}/audit?limit=100`),
      ]);
      const observed = obsRes.ok ? await obsRes.json() : null;
      const rules = rulesRes.ok ? await rulesRes.json() : [];
      const audit = auditRes.ok ? await auditRes.json() : [];
      setData({ observed, rules, audit });
      setErr("");
    } catch (e) {
      setErr(e.message || "Failed to load portal data.");
    }
  };

  useEffect(() => {
    refresh();
  }, [full, tab, search]);

  const run = async (fn) => {
    setBusy(true);
    setErr("");
    try {
      await fn();
      await refresh();
      reload?.();
    } catch (e) {
      setErr(e.message || "Action failed.");
    } finally {
      setBusy(false);
    }
  };

  const decide = (pat, action, note = reason) => run(() => post(`/portals/${encoded}/decide`, {
    changes: [{ pattern: pat, action, reason: note }],
    actor: { reason: note },
  }));

  const switchMode = (next) => run(() => post(`/portals/${encoded}/mode`, { mode: next, reason }));

  const allowAll = (enforce) => run(() => post(`/portals/${encoded}/allow-observed`, {
    enforce,
    actor: { reason: reason || "bulk allow observed traffic" },
  }));

  const obs = data.observed;
  const tabs = [
    { value: "undecided", label: `Undecided (${obs?.undecided ?? 0})` },
    { value: "allowed", label: `Allowed (${data.rules.filter((r) => r.action === "allow").length})` },
    { value: "denied", label: `Rejected (${data.rules.filter((r) => r.action === "deny").length})` },
    { value: "ips", label: `Direct IPs (${obs?.directIPs ?? 0})` },
    { value: "audit", label: "Audit Log" },
  ];

  const filteredRules = (action) => data.rules.filter((r) => r.action === action && (!search.trim() || r.pattern.includes(search.trim().toLowerCase())));

  return (
    <section className="details__section portal-policy">
      <h3 className="cy-mark">Portal policy</h3>
      <div className="actions">
        <Button size="s" variant={mode === "audit" ? "primary" : "secondary"} disabled={busy || mode === "audit"} onClick={() => switchMode("audit")}>
          Audit (permissive)
        </Button>
        <Button size="s" variant={mode === "enforce" ? "danger" : "secondary"} disabled={busy || mode === "enforce"} onClick={() => switchMode("enforce")}>
          Enforce (default-deny)
        </Button>
      </div>
      {obs?.undecided > 0 ? (
        <Notice tone="caution" label="Observed traffic">
          <p>{obs.undecided} undecided {obs.undecided === 1 ? "domain" : "domains"} seen. Explicitly rejected domains stay blocked.</p>
          <div className="actions">
            <Button size="xs" variant="secondary" disabled={busy} onClick={() => allowAll(false)}>Allow all observed</Button>
            {mode === "audit" ? (
              <Button size="xs" variant="primary" disabled={busy} onClick={() => allowAll(true)}>Allow all &amp; Enforce</Button>
            ) : null}
          </div>
        </Notice>
      ) : null}
      {err ? <Notice tone="alert">{err}</Notice> : null}
      <Field label="Reason (optional)" value={reason} onChange={(e) => setReason(e.target.value)} placeholder="Recorded in audit log" {...plain} />
      <form
        className="form"
        onSubmit={(e) => {
          e.preventDefault();
          if (pattern.trim()) decide(pattern.trim(), "allow").then(() => setPattern(""));
        }}
      >
        <InputGroup>
          <Input value={pattern} onChange={(e) => setPattern(e.target.value)} placeholder="Add domain or *.example.com" {...plain} />
          <Button size="s" type="submit" variant="secondary" disabled={busy || !pattern.trim()}>Allow</Button>
          <Button size="s" type="button" variant="danger" disabled={busy || !pattern.trim()} onClick={() => decide(pattern.trim(), "deny").then(() => setPattern(""))}>Reject</Button>
        </InputGroup>
      </form>
      <Tabs label="Portal data" indexed={false} value={tab} onChange={setTab} items={tabs} />
      {tab !== "audit" ? (
        <Input type="search" value={search} onChange={(e) => setSearch(e.target.value)} placeholder="Filter domains or IPs" {...plain} />
      ) : null}
      {tab === "undecided" ? (
        obs?.items?.length ? (
          <Table
            label="Undecided domains"
            columns={[{ key: "domain", label: "Domain" }, { key: "hits", label: "Hits" }, { key: "act", label: "Decision" }]}
            rows={obs.items.map((o) => {
              const wild = parentWildcard(o.target);
              return {
                domain: <><code>{o.target}</code><br /><small>{o.clients.join(", ")}</small></>,
                hits: o.allowedCount + o.auditedCount + o.deniedCount,
                act: (
                  <div className="actions">
                    <Button size="xs" variant="primary" disabled={busy} onClick={() => decide(o.target, "allow")}>Allow</Button>
                    {wild ? <Button size="xs" variant="secondary" disabled={busy} onClick={() => decide(wild, "allow")}>Allow {wild}</Button> : null}
                    <Button size="xs" variant="danger" disabled={busy} onClick={() => decide(o.target, "deny")}>Reject</Button>
                  </div>
                ),
              };
            })}
          />
        ) : <p className="empty">No undecided domains observed.</p>
      ) : null}
      {tab === "allowed" || tab === "denied" ? (
        filteredRules(tab === "allowed" ? "allow" : "deny").length ? (
          <Table
            label={tab === "allowed" ? "Allowed rules" : "Rejected rules"}
            columns={[{ key: "pat", label: "Pattern" }, { key: "why", label: "Context" }, { key: "act", label: "" }]}
            rows={filteredRules(tab === "allowed" ? "allow" : "deny").map((r) => ({
              pat: <code>{r.pattern}</code>,
              why: <small>{r.decidedBy} ({r.decidedVia}){r.reason ? ` - ${r.reason}` : ""}</small>,
              act: (
                <div className="actions">
                  <Button size="xs" variant="secondary" disabled={busy} onClick={() => decide(r.pattern, r.action === "allow" ? "deny" : "allow")}>
                    {r.action === "allow" ? "Reject" : "Allow"}
                  </Button>
                  <Button size="xs" variant="ghost" disabled={busy} onClick={() => decide(r.pattern, "clear")}>Clear</Button>
                </div>
              ),
            }))}
          />
        ) : <p className="empty">No {tab} rules.</p>
      ) : null}
      {tab === "ips" ? (
        obs?.items?.length ? (
          <Table
            label="Direct IP attempts"
            columns={[{ key: "dst", label: "Destination" }, { key: "hits", label: "Hits" }, { key: "verdict", label: "Last" }]}
            rows={obs.items.map((o) => ({
              dst: <><code>{o.target}{o.port ? `:${o.port}` : ""}</code> ({o.proto || "ip"})<br /><small>{o.clients.join(", ")}</small></>,
              hits: o.allowedCount + o.auditedCount + o.deniedCount,
              verdict: o.lastVerdict,
            }))}
          />
        ) : <p className="empty">No direct-to-IP bypass attempts recorded.</p>
      ) : null}
      {tab === "audit" ? (
        data.audit.length ? (
          <Table
            label="Audit log"
            columns={[{ key: "ev", label: "Event" }, { key: "who", label: "Actor" }]}
            rows={data.audit.map((e) => ({
              ev: <><code>{e.eventType}</code> {e.pattern ? <code>{e.pattern}</code> : null} {e.oldValue && e.newValue ? `${e.oldValue} -> ${e.newValue}` : e.newValue || e.oldValue}</>,
              who: <small>{e.actor} ({e.source}){e.reason ? ` - ${e.reason}` : ""}</small>,
            }))}
          />
        ) : <p className="empty">No audit entries yet.</p>
      ) : null}
    </section>
  );
}

// SecretValue accepts a single line because password inputs silently strip newlines.
function SecretValue({ value, onChange, onMultiline, instead = " Use cradle secret set.", ...rest }) {
  const [lines, setLines] = useState(false);
  return (
    <Field
      label="Value" type="password" value={value} hint="Single line. Not shown again." {...plain} {...rest} onChange={(e) => { setLines(false); onChange(e.target.value); }}
      onPaste={(e) => {
        const pasted = e.clipboardData.getData("text");
        const more = pasted.trim().includes("\n");
        if (!more) return;
        e.preventDefault();
        if (onMultiline) onMultiline(pasted);
        else setLines(true);
      }}
      error={lines ? `Multi-line values aren't supported here.${instead}` : undefined}
    />
  );
}

// dnsFromConfig returns the first IPv4 address from a wg-quick [Interface] DNS= line, or "".
function dnsFromConfig(text) {
  let section = "";
  for (const raw of text.split("\n")) {
    const line = raw.split("#")[0].trim();
    if (!line) continue;
    if (line.startsWith("[")) {
      section = line.toLowerCase();
      continue;
    }
    if (section !== "[interface]") continue;
    const eq = line.indexOf("=");
    if (eq < 0 || line.slice(0, eq).trim().toLowerCase() !== "dns") continue;
    for (const part of line.slice(eq + 1).split(",")) {
      const ip = part.trim();
      const octets = ip.split(".");
      if (octets.length === 4 && octets.every((o) => /^\d{1,3}$/.test(o) && Number(o) <= 255)) return ip;
    }
  }
  return "";
}

const NEW = "new";
const sentence = (text) => text && `${text[0].toUpperCase()}${text.slice(1)}.`;

// ServiceDialog creates a prefab service (Type=) or edits an existing node's
// settings, building fields from the service type.
function ServiceDialog({ graph, node, ...dialog }) {
  const { tenant, types, secrets } = graph;
  const [name, setName] = useState(node?.name ?? "");
  const [settings, setSettings] = useState(() => Object.fromEntries((node?.settings ?? []).map((s) => [s.key, s.value])));
  const [added, setAdded] = useState({}); // the new secret of each setting with NEW
  const [dnsTouched, setDnsTouched] = useState(Boolean(node));
  const [sure, setSure] = useState(false);
  const type = types.find((t) => t.name === settings.Type) ?? types[0];
  // An empty tenant has no direct in its graph.
  const exits = graph.nodes.length ? graph.nodes.filter((n) => n.route === "default") : [{ id: "direct", name: "direct", detail: "internet" }];
  const [via, setVia] = useState((exits.find((n) => n.name === "direct") ?? exits[0]).id);
  const networks = graph.nodes.filter((n) => n.kind === "network" && n.actions);
  const [used, setUsed] = useState([]); // the networks that can use it

  const files = type.settings.filter((s) => s.file);
  const valueOf = ({ key, file, required }) => settings[key] ?? (file && required && !node ? NEW : "");
  const free = (own) => (secrets.some((s) => ownName(s.name) === own) ? "" : own);
  const secretOf = ({ key }) => ({ name: free(files.length > 1 ? `${name}-${key.toLowerCase()}` : name), value: "", ...added[key] });
  const fresh = files.filter((s) => valueOf(s) === NEW).map(secretOf);
  const set = (key, value) => setSettings((old) => ({ ...old, [key]: value }));
  const setSecret = (key, part) => setAdded((old) => ({ ...old, [key]: { ...old[key], ...part } }));

  const service = fullName(name, tenant);
  const host = `${name}.${ZONE}`;
  const exit = exits.find((n) => n.id === via).name;
  const chosen = networks.filter((n) => used.includes(n.id));
  const risky = !node && !!type.exit && chosen.some((n) => routeOf(graph, n.id, "default"));
  const hasNetworkRoutes = graph.edges.some((e) => e.kind === "route" && e.from.startsWith("network:"));
  const does = effects(graph, node ? [] : [
    { from: `service:${service}`, was: "", to: exit },
    ...chosen.map((n) => ({ from: n.id, was: type.exit ? routeOf(graph, n.id, "default") : "", to: name })),
  ], { exitChanged: !node && !!type.exit && hasNetworkRoutes });
  const boxes = [...new Set(chosen.flatMap((n) => boxesBehind(graph, n.id)))];
  const send = async () => {
    const body = {
      settings: Object.fromEntries([
        ...type.settings.map((s) => [s.key, valueOf(s) === NEW && s.file ? `secret:${secretOf(s).name}` : valueOf(s).trim()]),
        ...(type.exit ? [["DNS", (settings.DNS ?? "").trim()]] : []),
      ]),
      secrets: Object.fromEntries(fresh.map((s) => [s.name, s.value])),
    };
    if (node) {
      await post(`/services/${service}`, body);
      return `Updated ${name}.`;
    }
    await post("/services", { ...body, tenant, name, type: type.name, via: exit, networks: chosen.map((n) => n.name), replace: risky });
    return `Added ${name}.${!type.exit && chosen.length ? ` Boxes can reach it at http://${host}.` : ""}${restartText(does)}`;
  };
  const complete = name && type.settings.every((s) => !s.required || valueOf(s)) && fresh.every((s) => s.name && s.value) && (!risky || sure);
  return (
    <Dialog {...dialog} send={send} title={node ? "Edit service" : "New service"} code={node ? `Service ${name}` : `Tenant ${tenant}`} danger={risky} disabled={!complete}>
      {types.length > 1 && !node ? (
        <Select
          label="Type" value={type.name} onChange={(t) => { set("Type", t); setSure(false); }}
          options={types.map((t) => ({ value: t.name, label: t.name, code: t.exit ? `exit ${t.exit}` : undefined }))}
        />
      ) : null}
      <p><code>{type.name}</code> is {type.about}.</p>
      {node ? null : <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required" placeholder={type.exit ? "vpn" : "api"} />}
      {type.settings.map((s) => {
        const props = { label: s.key.replace(/([a-z])([A-Z])/g, "$1 $2"), value: valueOf(s), hint: sentence(s.usage), code: s.required ? "Required" : undefined };
        if (!s.file) return <Field key={s.key} {...props} {...plain} onChange={(e) => set(s.key, e.target.value)} />;
        return (
          <fieldset key={s.key}>
            <Select
              {...props} onChange={(v) => set(s.key, v)}
              options={[
                { value: NEW, label: "New secret" }, ...(s.required ? [] : [{ value: "", label: "None" }]),
                ...secrets.map(({ name }) => ({ value: `secret:${ownName(name)}`, label: ownName(name), code: "secret" })),
              ]}
            />
            {valueOf(s) === NEW ? (
              <>
                <Field label="Secret name" value={secretOf(s).name} onChange={(e) => setSecret(s.key, { name: e.target.value })} {...plain} />
                {s.multiline ? (
                  <Field
                    label="Value" multiline rows={8} value={secretOf(s).value} {...plain}
                    hint="Can have several lines. Not shown again."
                    placeholder={"[Interface]\nPrivateKey = ...\nAddress = 10.64.0.2/32\n\n[Peer]\nPublicKey = ...\nAllowedIPs = 0.0.0.0/0\nEndpoint = ...:51820"}
                    onChange={(e) => {
                      const v = e.target.value;
                      setSecret(s.key, { value: v });
                      if (type.exit && !dnsTouched) set("DNS", dnsFromConfig(v));
                    }}
                  />
                ) : (
                  <SecretValue value={secretOf(s).value} onChange={(value) => setSecret(s.key, { value })} />
                )}
              </>
            ) : null}
          </fieldset>
        );
      })}
      {type.exit ? (
        <Field
          label="DNS" value={settings.DNS ?? ""} onChange={(e) => { setDnsTouched(true); set("DNS", e.target.value); }}
          {...plain} placeholder="1.1.1.1" hint="IPv4 resolver to use through this exit (default 1.1.1.1 and 1.0.0.1)."
        />
      ) : null}
      {node ? <p>Saving restarts the service if it is running.</p> : (
        <>
          <Select label={type.exit ? "Reaches its endpoint through" : "Reaches its hosts through"} value={via} onChange={setVia} options={exits.map(serviceOption)} />
          <fieldset>
            <legend className="cy-mark">{type.exit ? "Networks using it as default" : "Networks that can use it"}</legend>
            {networks.map((n) => {
              const was = type.exit ? routeOf(graph, n.id, "default") : "";
              return (
                <Checkbox
                  key={n.id} label={was ? `${n.name} (replaces default: ${was})` : n.name}
                  checked={used.includes(n.id)}
                  onChange={(on) => {
                    setSure(false);
                    setUsed((old) => (on ? [...old, n.id] : old.filter((id) => id !== n.id)));
                  }}
                />
              );
            })}
            {networks.length ? null : <p>This tenant has no networks yet.</p>}
          </fieldset>
          {type.exit ? (
            <p>
              {chosen.length === 0 ? "No network uses it as default yet."
                : boxes.length ? <>{boxes.length === 1 ? "Box" : "Boxes"} <code>{boxes.join(", ")}</code> will use it as their default exit.</>
                : <>{chosen.length === 1 ? "Network" : "Networks"} <code>{chosen.map((n) => n.name).join(", ")}</code> will use it as default.</>}
            </p>
          ) : (
            <p>{boxes.length ? <>{boxes.length === 1 ? "Box" : "Boxes"} <code>{boxes.join(", ")}</code> can reach it at <code>http://{host}</code>.</> : "No box can reach it yet."}</p>
          )}
          <Effects of={does} />
          {risky ? <Checkbox label="Change where all other traffic goes" checked={sure} onChange={setSure} /> : null}
        </>
      )}
    </Dialog>
  );
}

function RemoveService({ graph, node, remove, ...dialog }) {
  const name = (id) => graph.nodes.find((n) => n.id === id).name;
  const routes = graph.edges.filter((e) => e.kind === "route");
  const clients = routes.filter((e) => e.to === node.id);
  const own = routes.filter((e) => e.from === node.id);
  const hasNetworkRoutes = routes.some((e) => e.from.startsWith("network:"));
  const send = async () => {
    await post(`/services/${node.id.split(":")[1]}/remove`);
    return `Removed ${node.name}.`;
  };
  return (
    <Dialog {...dialog} send={send} title="Remove service" code={`Service ${node.name}`} button="Remove" danger disabled={clients.length > 0}>
      {clients.length ? <p>Remove routes to this service first (from <code>{clients.map((e) => name(e.from)).join(", ")}</code>).</p> : <p>This stops the service and deletes its settings. Its secrets are kept.</p>}
      {clients.length ? null : <Effects of={effects(graph, own.flatMap((e) => e.names.map(() => ({ from: e.from, was: name(e.to), to: "" }))), { exitChanged: node.route === "default" && hasNetworkRoutes })} />}
    </Dialog>
  );
}

const BOX_FIELDS = [
  { key: "CPU", label: "CPUs", placeholder: "1" },
  { key: "Memory", label: "Memory", placeholder: "1G" },
  { key: "DiskSize", label: "Disk", placeholder: "50G" },
];
const MORE_BOX_FIELDS = [
  { key: "Exec", label: "Command", placeholder: "Image default" },
  { key: "User", label: "User", placeholder: "Image default" },
  { key: "WorkingDirectory", label: "Working directory", placeholder: "Image default" },
  { key: "Volume", label: "Volumes", multiline: true, rows: 3, placeholder: "/data\n/srv" },
  { key: "DataSize", label: "Data disk", placeholder: "Same as Disk" },
  { key: "MemoryMin", label: "Minimum memory", placeholder: "25% of Memory" },
];

const linesOf = (text) => text.split("\n").map((line) => line.trim()).filter(Boolean);

// BoxDialog creates a box or edits node. It sends only the settings that were
// edited, and gets the names of variables without their values. Names with
// spaces come as "(not shown)", and can't be edited.
function BoxDialog({ graph, node, ...dialog }) {
  const { tenant } = graph;
  const networks = graph.nodes.filter((n) => n.kind === "network" && n.actions).map((n) => n.name);
  const [was] = useState(() => {
    const all = (key) => (node?.settings ?? []).filter((s) => s.key === key).map((s) => s.value).join("\n");
    const keys = ["Network", "Root", "Autostart", "Image", ...[...BOX_FIELDS, ...MORE_BOX_FIELDS].map((f) => f.key)];
    return Object.fromEntries(keys.map((key) => [key, all(key)]));
  });
  const [name, setName] = useState(node?.name ?? "");
  const [form, setForm] = useState({ ...was, Network: was.Network || (networks[0] ?? "") });
  const [had] = useState(() => [...new Set((node?.settings ?? []).filter((s) => s.key === "Env").map((s) => s.value))].filter((name) => !name.includes(" ")));
  const [env, setEnv] = useState(() => had.map((name) => ({ id: name, name, kept: true, value: "" })));
  const [start, setStart] = useState(true);

  const set = (key, value) => setForm((old) => ({ ...old, [key]: value }));
  const setVariable = (id, part) => setEnv((old) => old.map((v) => (v.id === id ? { ...v, ...part } : v)));
  const changed = Object.keys(form).filter((key) => linesOf(form[key]).join("\n") !== was[key]);
  const autostart = ["yes", "true", "1"].includes(form.Autostart);
  const running = !!node?.actions.includes("stop");
  const names = env.map((v) => v.name.trim());
  const twice = names.find((name, i) => name && names.indexOf(name) < i);
  const newEnv = Object.fromEntries([
    ...had.filter((name) => !names.includes(name)).map((name) => [name, null]),
    ...env.filter((v) => !v.kept || v.value).map((v) => [v.name.trim(), v.value]),
  ]);
  const envEdited = Object.keys(newEnv).length > 0;
  const replaces = node && form.Image.trim() && form.Root !== "keep" && (changed.includes("Image") || changed.includes("Root"));
  const restart = running && (envEdited || changed.some((key) => key !== "Autostart"));

  const send = async () => {
    const body = { settings: Object.fromEntries(changed.map((key) => [key, linesOf(form[key])])), env: newEnv };
    if (node) {
      await post(`/boxes/${fullName(name, tenant)}`, body);
      return `Updated ${name}.${restart ? ` Restart ${name} to apply this change.` : ""}`;
    }
    await post("/boxes", { ...body, tenant, name, start });
    return `Added ${name}.${start ? " It is starting." : ""}`;
  };
  const field = ({ key, ...rest }) => (
    <Field key={key} {...rest} {...plain} value={form[key]} onChange={(e) => set(key, e.target.value)} />
  );
  const options = [...new Set([...networks, form.Network])].filter(Boolean);
  const complete = name && form.Network && (!node || changed.length > 0 || envEdited) && names.every(Boolean) && !twice;
  return (
    <Dialog {...dialog} send={send} title={node ? "Edit box" : "New box"} code={node ? `Box ${name}` : `Tenant ${tenant}`} disabled={!complete}>
      {node ? null : <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required" placeholder="web" />}
      {options.length ? <Select label="Network" value={form.Network} onChange={(v) => set("Network", v)} options={options.map((n) => ({ value: n, label: n }))} />
        : <Notice tone="caution">This tenant has no networks yet. Create one with <code>cradle network create {fullName("dev", tenant)}</code>.</Notice>}
      {field({ key: "Image", label: "Image", placeholder: node ? "None, keeps the disk" : graph.defaultImage })}
      {BOX_FIELDS.map(field)}
      <fieldset>
        <legend className="cy-mark">Environment variables</legend>
        {env.map((v) => (
          <div key={v.id} className="variable">
            {v.kept ? <code>{v.name}</code> : <Field label="Variable" value={v.name} onChange={(e) => setVariable(v.id, { name: e.target.value })} {...plain} />}
            <SecretValue value={v.value} onChange={(value) => setVariable(v.id, { value })} instead="" hint={undefined} aria-label={`Value of ${v.name || "the new variable"}`} placeholder={v.kept ? "Unchanged" : undefined} />
            <Button size="xs" className="remove" aria-label={`Remove ${v.name || "the new variable"}`} onClick={() => setEnv((old) => old.filter((o) => o.id !== v.id))}>Remove</Button>
          </div>
        ))}
        {twice ? <p><code>{twice}</code> is there twice.</p> : null}
        <div className="actions"><Button size="s" onClick={() => setEnv((old) => [...old, { id: crypto.randomUUID(), name: "", value: "" }])}>Add variable</Button></div>
      </fieldset>
      <Checkbox label="Start with the host" checked={autostart} onChange={(on) => set("Autostart", on ? "yes" : "")} />
      {node ? null : <Checkbox label="Start now" checked={start} onChange={setStart} />}
      <details>
        <summary className="cy-mark">More settings</summary>
        <div className="form">
          {MORE_BOX_FIELDS.map(field)}
          <Select
            label="When the image changes" value={form.Root} onChange={(v) => set("Root", v)}
            options={[{ value: "", label: "As the image specifies" }, { value: "replace", label: "Replace the root disk" }, { value: "keep", label: "Keep the root disk" }]}
          />
        </div>
      </details>
      {replaces ? (
        <Notice tone="caution">If the root disk isn't from this image, the next start replaces it{form.Root ? "" : ", unless the image specifies to keep it"}. The box then loses all files outside its volumes.</Notice>
      ) : null}
      {restart ? <Notice tone="caution"><code>{name}</code> must restart to apply this change.</Notice> : null}
    </Dialog>
  );
}

function RemoveBox({ graph, node, remove, ...dialog }) {
  const [purge, setPurge] = useState(false);
  const stopped = !node.actions.includes("stop");
  const ports = graph.edges.some((e) => e.kind === "port" && e.to === node.id);
  const send = async () => {
    await post(`/boxes/${node.id.split(":")[1]}/remove`, { purge });
    return `Removed ${node.name}.${purge ? "" : " Its disks are kept."}`;
  };
  return (
    <Dialog {...dialog} send={send} title="Remove box" code={`Box ${node.name}`} button="Remove" danger disabled={!stopped}>
      {stopped ? (
        <>
          <p>This deletes the box's settings{ports ? " and stops serving its ports" : ""}.{purge ? "" : " Its disks, credentials and the grants for the whole box are kept, and a new box with this name gets them."}</p>
          <Checkbox label="Also destroy its disks, credentials and grants" checked={purge} onChange={setPurge} />
          {purge ? <Notice tone="alert">All files in the box are lost. This can't be undone.</Notice> : null}
        </>
      ) : <p>Stop this box first.</p>}
    </Dialog>
  );
}

function isMultilineSecret(graph, secret) {
  if (!secret?.services?.length || !graph.types?.length) return false;
  const ref = `secret:${ownName(secret.name)}`;
  return secret.services.some((full) => {
    const node = graph.nodes.find((n) => n.id === `service:${full}`);
    const typeName = node?.settings?.find((s) => s.key === "Type")?.value;
    const type = graph.types.find((t) => t.name === typeName);
    return type?.settings.some((s) => s.multiline && node.settings.some((kv) => kv.key === s.key && kv.value === ref));
  });
}

// SecretDialog adds a secret, or replaces the value of secret.
function SecretDialog({ graph, secret, ...dialog }) {
  const [name, setName] = useState(secret ? ownName(secret.name) : "");
  const [value, setValue] = useState("");
  const [multiline, setMultiline] = useState(() => isMultilineSecret(graph, secret));
  const services = secret?.services ?? [];
  const send = async () => {
    if (secret) await post(`/secrets/${secret.name}`, { value });
    else await post("/secrets", { tenant: graph.tenant, name, value });
    return `${secret ? "Replaced" : "Added"} secret ${name}.`;
  };
  return (
    <Dialog {...dialog} send={send} title={secret ? "Replace secret" : "New secret"} code={secret ? `Secret ${name}` : `Tenant ${graph.tenant}`} disabled={!name || !value}>
      {secret ? null : <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required" placeholder="api-key" />}
      {multiline ? (
        <Field label="Value" multiline rows={8} value={value} onChange={(e) => setValue(e.target.value)} {...plain} data-autofocus={secret ? "" : undefined} hint="Can have several lines. Not shown again." />
      ) : (
        <SecretValue value={value} onChange={setValue} onMultiline={(pasted) => { setMultiline(true); setValue(pasted); }} data-autofocus={secret ? "" : undefined} />
      )}
      <Checkbox label="Multi-line value" checked={multiline} onChange={setMultiline} />
      {services.length ? <p>This restarts <code>{services.map(ownName).join(", ")}</code>, if running.</p> : null}
    </Dialog>
  );
}

function RemoveSecret({ graph, secret, remove, ...dialog }) {
  const name = ownName(secret.name);
  const send = async () => {
    await post(`/secrets/${secret.name}/remove`);
    return `Removed secret ${name}.`;
  };
  return (
    <Dialog {...dialog} send={send} title="Remove secret" code={`Secret ${name}`} button="Remove" danger>
      <p>Deletes this secret. No service uses it.</p>
    </Dialog>
  );
}

const ALL = "";

// canChange reports whether the credentials of a box can be changed.
const canChange = (box) => box.status !== "can't be used";

// CredentialDialog sets a credential of a box, or of all boxes of the tenant.
// box is a short name or ALL. If name and box are given, only the value is asked for.
function CredentialDialog({ graph, name: fixed, box: fixedBox, replace = false, gone, ...dialog }) {
  const boxes = graph.nodes.filter((n) => n.kind === "box" && n.settings && canChange(n)).map((n) => n.name);
  const known = [...new Set(graph.nodes.flatMap((n) => (n.credentials ?? []).map((slot) => slot.name)))];
  const [name, setName] = useState(fixed ?? "");
  const [box, setBox] = useState(fixedBox ?? ALL);
  const [value, setValue] = useState("");
  const send = async () => {
    // Keys in PEM format need the last line break, which is easily lost when copying.
    const text = value.includes("\n") && !value.endsWith("\n") ? `${value}\n` : value;
    await post("/credentials", { tenant: graph.tenant, box, name, value: text, replace });
    return `${replace ? "Replaced" : "Set"} credential ${name}.`;
  };
  return (
    <Dialog {...dialog} send={send} title={replace ? "Replace credential" : "New credential"} code={fixed ? `Credential ${name}` : `Tenant ${graph.tenant}`} disabled={!name || !value}>
      {fixed ? null : (
        <Field
          label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required"
          placeholder={known[0] ?? "ssh-key"}
          hint={known.length ? (
            <>Used by images: {known.map((k, i) => (
              <span key={k}>{i > 0 ? ", " : null}<button type="button" className="link" onClick={() => setName(k)}>{k}</button></span>
            ))}</>
          ) : undefined}
        />
      )}
      {fixedBox === undefined ? (
        <Select label="For" value={box} onChange={setBox} options={[{ value: ALL, label: "All boxes" }, ...boxes.map((b) => ({ value: b, label: b, code: "box" }))]} />
      ) : <p>For {box === ALL ? "all boxes of this tenant" : <>box <code>{box}</code></>}.</p>}
      <Field label="Value" multiline rows={4} value={value} onChange={(e) => setValue(e.target.value)} {...plain} data-autofocus={fixed ? "" : undefined} hint="Can have several lines. Not shown again." />
    </Dialog>
  );
}

function RemoveCredential({ graph, name, box, remove, ...dialog }) {
  const send = async () => {
    await post("/credentials/remove", { tenant: graph.tenant, box, name });
    return `Removed credential ${name}.`;
  };
  const fallback = box !== ALL && graph.credentials.some((c) => !c.box && c.name === name);
  return (
    <Dialog {...dialog} send={send} title="Remove credential" code={`Credential ${name}`} button="Remove" danger>
      <p>{box === ALL ? "Boxes without their own can no longer use it." : fallback ? <>Box <code>{box}</code> gets the one for all boxes instead.</> : <>Box <code>{box}</code> can no longer use it.</>}</p>
    </Dialog>
  );
}

const CredentialActions = ({ name, box, compact }) => {
  const { open } = useContext(View);
  const label = `${name} ${box === ALL ? "for all boxes" : `for ${box}`}`;
  if (compact) {
    return (
      <div className="actions">
        <Button size="xs" variant="ghost" className="icon-btn" title={`Replace ${label}`} aria-label={`Replace ${label}`} onClick={() => open(CredentialDialog, { name, box, replace: true })}>
          <ActionIcon name="edit" />
        </Button>
        <Button size="xs" variant="ghost" className="icon-btn remove" title={`Remove ${label}`} aria-label={`Remove ${label}`} onClick={() => open(RemoveCredential, { name, box, remove: true })}>
          <ActionIcon name="remove" />
        </Button>
      </div>
    );
  }
  return (
    <div className="actions">
      <Button size="xs" aria-label={`Replace ${label}`} onClick={() => open(CredentialDialog, { name, box, replace: true })}>Replace</Button>
      <Button size="xs" className="remove" aria-label={`Remove ${label}`} onClick={() => open(RemoveCredential, { name, box, remove: true })}>Remove</Button>
    </div>
  );
};

// Slots lists the credentials that the image of a box declares, if known.
function Slots({ node }) {
  const { graph, open } = useContext(View);
  if (!graph.credentials || !node.settings || !node.credentials) return null;
  const from = { box: "Set for this box", tenant: "Set for all boxes" };
  return (
    <section className="details__section">
      <h3 className="cy-mark">Credentials</h3>
      {node.credentials.length ? (
        <ul className="slot-list">
          {node.credentials.map((slot) => (
            <li key={slot.name} className="slot-item">
              <div className="slot-item__info">
                <code>{slot.name}</code>
                <span className="slot-item__meta">{from[slot.from] ?? "Not set"}{slot.about ? ` - ${slot.about}` : ""}</span>
              </div>
              {!canChange(node) ? null : slot.from === "box" ? <CredentialActions name={slot.name} box={node.name} compact /> : (
                <Button
                  size="xs" variant="ghost" className="icon-btn"
                  title={`${slot.from ? "Override" : "Set"} ${slot.name} for ${node.name}`}
                  aria-label={`${slot.from ? "Override" : "Set"} ${slot.name} for ${node.name}`}
                  onClick={() => open(CredentialDialog, { name: slot.name, box: node.name, gone: true })}
                >
                  <ActionIcon name={slot.from ? "edit" : "route"} />
                </Button>
              )}
            </li>
          ))}
        </ul>
      ) : <p>The image of this box declares none.</p>}
    </section>
  );
}

function Credentials() {
  const { graph, search, open } = useContext(View);
  const words = search.toLowerCase().split(/\s+/);
  const boxes = graph.nodes.filter((n) => n.kind === "box" && n.settings);
  const rows = graph.credentials.map(({ name, box, modified }) => {
    const id = box && `box:${box}`;
    const eligible = boxes.filter((n) => !id || n.id === id);
    const users = eligible.filter((n) => n.credentials?.some((slot) => slot.name === name && slot.from === (id ? "box" : "tenant")));
    return { name, id, box: box ? ownName(box) : ALL, modified, users, unused: !users.length && eligible.every((n) => n.credentials), at: boxes.find((n) => n.id === id) };
  }).filter((c) => words.every((word) => [c.name, c.box || "all boxes", ...c.users.map((n) => n.name)].join(" ").toLowerCase().includes(word)));
  return (
    <section>
      <h2 className="cy-mark">Credentials of boxes</h2>
      <p className="subhead">Available to boxes in <code>/run/cyac/credentials</code>. Values are never shown.</p>
      {rows.length ? (
        <Table
          label="Credentials of boxes" columns={[{ key: "name", label: "Name", width: "30%", code: true }, { key: "box", label: "For" }, { key: "set", label: "Set" }, { key: "users", label: "Used by" }, { key: "actions", label: "Actions" }]}
          rows={rows.map((c) => ({
            name: c.name, set: new Date(c.modified).toLocaleString("en-GB"),
            box: !c.id ? "All boxes" : c.at ? <Link id={c.id}>{c.box}</Link> : `${c.box} (removed)`,
            users: c.users.length ? c.users.map((n) => <div key={n.id}><Link id={n.id}>{n.name}</Link></div>) : c.unused ? "nothing" : null,
            actions: !c.id || c.at && canChange(c.at) ? <CredentialActions name={c.name} box={c.box} /> : null,
          }))}
        />
      ) : <p className="empty-state">{graph.credentials.length ? "Nothing matches." : "This tenant has no credentials yet."}</p>}
    </section>
  );
}

// SecretsView has the secrets of services and the credentials of boxes.
function SecretsView() {
  const { graph } = useContext(View);
  return <div className="list">{graph.secrets ? <Secrets /> : null}{graph.credentials ? <Credentials /> : null}</div>;
}

function Secrets() {
  const { graph, search, open } = useContext(View);
  const words = search.toLowerCase().split(/\s+/);
  const found = graph.secrets.filter((s) => words.every((word) => [s.name, ...(s.services ?? [])].join(" ").includes(word)));
  return (
    <section>
      <h2 className="cy-mark">Secrets of services</h2>
      <p className="subhead">Available only to services. Values are never shown.</p>
      {found.length ? (
        <Table
          label="Secrets" columns={[{ key: "name", label: "Name", width: "30%", code: true }, { key: "set", label: "Set" }, { key: "services", label: "Used by" }, { key: "actions", label: "Actions" }]}
          rows={found.map((secret) => {
            const name = ownName(secret.name);
            return {
              name, set: new Date(secret.modified).toLocaleString("en-GB"),
              services: secret.services?.map((s) => <div key={s}><Link id={`service:${s}`}>{ownName(s)}</Link></div>) ?? "nothing",
              actions: (
                <div className="actions">
                  <Button size="xs" aria-label={`Replace ${name}`} onClick={() => open(SecretDialog, { secret })}>Replace</Button>
                  {secret.services ? null : <Button size="xs" className="remove" aria-label={`Remove ${name}`} onClick={() => open(RemoveSecret, { secret, remove: true })}>Remove</Button>}
                </div>
              ),
            };
          })}
        />
      ) : <p className="empty-state">{graph.secrets.length ? "Nothing matches." : "This tenant has no secrets yet."}</p>}
    </section>
  );
}

// portsOf lists the exposed ports of a box, at each endpoint.
const portsOf = (graph, id) => graph.edges.filter((e) => e.kind === "port" && e.to === id)
  .flatMap((edge) => (edge.names ?? []).map((n) => ({ endpoint: edge.from.split(":")[1], ...n })));

// PortDialog exposes a port of a box, or changes one that it has.
function PortDialog({ graph, node, ...dialog }) {
  const endpoints = graph.endpoints ?? [];
  const [name, setName] = useState("");
  const [port, setPort] = useState("");
  const [endpoint, setEndpoint] = useState(endpoints[0] ?? "");
  const [pub, setPub] = useState(false);
  const num = Number(port);
  const valid = name.trim() && Number.isInteger(num) && num >= 1 && num <= 65535 && endpoint;
  const same = portsOf(graph, node.id).filter((p) => p.name === name.trim());
  const changes = valid && same.some((p) => p.port !== num || !!p.public !== pub);
  const send = async () => {
    const full = node.id.split(":")[1];
    await post(`/boxes/${full}/ports`, { name: name.trim(), port: num, endpoint, public: pub, replace: changes });
    return `Exposed ${name.trim()} (:${num}) on ${node.name}.`;
  };
  return (
    <Dialog {...dialog} send={send} title="Expose port" code={`Box ${node.name}`} button={changes ? "Change" : "Expose"} disabled={!valid}>
      <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required" placeholder="http" />
      <Field label="Port" value={port} onChange={(e) => setPort(e.target.value)} {...plain} code="Required" placeholder="8080" />
      {endpoints.length > 1 ? (
        <Select label="Endpoint" value={endpoint} onChange={setEndpoint} options={endpoints.map((ep) => ({ value: ep, label: ep }))} />
      ) : null}
      <Checkbox label="Public (no login required)" checked={pub} onChange={setPub} />
      {changes ? (
        <Notice tone="caution">
          <code>{name.trim()}</code> is now {same.map((p) => `:${p.port}, ${p.public ? "public" : "private"} at ${p.endpoint}`).join("; ")}. This makes it :{num}, {pub ? "public" : "private"} at {[...new Set([...same.map((p) => p.endpoint), endpoint])].join(", ")}.
        </Notice>
      ) : null}
    </Dialog>
  );
}

// RemovePort stops serving a port of box id at one endpoint.
function RemovePort({ graph, id, port, remove, ...dialog }) {
  const [, full] = id.split(":");
  const box = ownName(full);
  const send = async () => {
    await post(`/boxes/${full}/ports/remove`, { name: port.name, endpoint: port.endpoint });
    return `Unexposed ${port.name} on ${box}.`;
  };
  return (
    <Dialog {...dialog} send={send} title="Unexpose port" code={`Box ${box}`} button="Remove" danger>
      <p>This stops serving <code>{port.url ?? `${port.name} :${port.port}`}</code> at {port.endpoint}, and deletes the grants for it there. Exposing it again doesn't bring them back.</p>
    </Dialog>
  );
}

// UnexposeButton opens RemovePort.
function UnexposeButton({ id, port }) {
  const { name, open } = useContext(View);
  return (
    <Button
      size="xs" variant="ghost" className="icon-btn remove"
      title={`Unexpose ${port.name}`} aria-label={`Unexpose ${port.name} on ${name(id)}, ${port.endpoint}`}
      onClick={() => open(RemovePort, { id, port, remove: true })}
    >
      <ActionIcon name="remove" />
    </Button>
  );
}

// BoxPorts lists exposed and latent (image-defined) ports of a box.
function BoxPorts({ node }) {
  const { graph, run, open } = useContext(View);
  const full = node.id.split(":")[1];
  const exposed = portsOf(graph, node.id);
  const exposedNames = new Set(exposed.map((p) => p.name));
  const latent = Object.entries(node.imagePorts ?? {})
    .filter(([portName]) => !exposedNames.has(portName))
    .sort(([a], [b]) => a.localeCompare(b));
  const canExpose = (graph.endpoints?.length ?? 0) > 0;
  if (!exposed.length && !latent.length && !canExpose) return null;
  return (
    <section className="details__section">
      <div className="section-head">
        <h3 className="cy-mark">Ports</h3>
        {canExpose ? (
          <Button size="xs" variant="ghost" className="icon-btn" title="Expose port" aria-label={`Expose port on ${node.name}`} onClick={() => open(PortDialog, { node })}>
            <ActionIcon name="route" />
          </Button>
        ) : null}
      </div>
      {exposed.length || latent.length ? (
        <ul className="slot-list">
          {exposed.map((p) => (
            <li key={`${p.endpoint}:${p.name}`} className="slot-item">
              <div className="slot-item__info">
                <span>
                  <code>{p.url ? <a href={p.url} target="_blank" rel="noreferrer">{p.url}</a> : `${p.name} :${p.port}`}</code>
                  {p.public ? <> <Badge tone="caution">Public</Badge></> : null}
                </span>
                <span className="slot-item__meta">{p.name} :{p.port} / {p.endpoint}</span>
              </div>
              <UnexposeButton id={node.id} port={p} />
            </li>
          ))}
          {latent.map(([portName, portNum]) => (
            <li key={`latent:${portName}`} className="slot-item">
              <div className="slot-item__info">
                <code>{portName} :{portNum}</code>
                <span className="slot-item__meta">Image port (not exposed)</span>
              </div>
              {canExpose ? (
                <Button
                  size="xs" variant="secondary"
                  title={`Expose ${portName} :${portNum}`}
                  onClick={() => run(`/boxes/${full}/ports`, `Exposed ${portName} (:${portNum}) on ${node.name}.`, { name: portName, port: portNum })}
                >
                  Expose
                </Button>
              ) : null}
            </li>
          ))}
        </ul>
      ) : <p className="subhead">No ports exposed.</p>}
    </section>
  );
}

// Ports lists the exposed and latent (image-defined) ports of boxes.
function Ports() {
  const { graph, search, name, run } = useContext(View);
  const words = search.toLowerCase().split(/\s+/);
  const ports = graph.edges.filter((e) => e.kind === "port").flatMap((edge) => (edge.names ?? []).map((n) => ({ edge, n })))
    .filter(({ edge, n }) => {
      const text = [name(edge.from), name(edge.to), n.name, n.port, n.url, n.public && "public"].join(" ").toLowerCase();
      return words.every((word) => text.includes(word));
    });
  const exposedByBox = new Map();
  for (const edge of graph.edges.filter((e) => e.kind === "port")) {
    const set = exposedByBox.get(edge.to) ?? new Set();
    for (const n of edge.names ?? []) set.add(n.name);
    exposedByBox.set(edge.to, set);
  }
  const canExpose = (graph.endpoints?.length ?? 0) > 0;
  const latent = graph.nodes.filter((n) => n.kind === "box" && n.imagePorts)
    .flatMap((box) => Object.entries(box.imagePorts)
      .filter(([portName]) => !exposedByBox.get(box.id)?.has(portName))
      .map(([portName, portNum]) => ({ box, portName, portNum })))
    .filter(({ box, portName, portNum }) => words.every((w) => [box.name, portName, portNum].join(" ").toLowerCase().includes(w)));
  return (
    <div className="list">
      <section>
        <h2 className="cy-mark"><Icon name="external" /> Exposed ports</h2>
        {ports.length ? (
          <Table
            label="Exposed ports" columns={[{ key: "url", label: "URL", width: "45%" }, { key: "box", label: "Box" }, { key: "port", label: "Port" }, { key: "endpoint", label: "Endpoint" }, { key: "actions", label: "Actions" }]}
            rows={ports.map(({ edge, n }) => {
              const ep = name(edge.from);
              return {
                url: <>{n.url ? <code><a href={n.url} target="_blank" rel="noreferrer">{n.url}</a></code> : "not served"} {n.public ? <Badge tone="caution">Public</Badge> : null}{n.url ? null : <Problem texts={edge.problems?.filter((text) => text.startsWith(`Port ${n.name} `))} />}</>,
                box: <Link id={edge.to}>{name(edge.to)}</Link>, port: <code>{n.name} :{n.port}</code>, endpoint: <Link id={edge.from}>{ep}</Link>,
                actions: <UnexposeButton id={edge.to} port={{ endpoint: ep, ...n }} />,
              };
            })}
          />
        ) : <p className="empty-state">{graph.edges.some((e) => e.kind === "port") ? "Nothing matches." : "No box has an exposed port."}</p>}
      </section>
      {latent.length ? (
        <section>
          <h2 className="cy-mark"><Icon name="terminal" /> Image ports</h2>
          <p className="subhead">Declared by box images and ready to expose in one click.</p>
          <Table
            label="Image ports" columns={[{ key: "box", label: "Box" }, { key: "port", label: "Port" }, { key: "actions", label: "Actions" }]}
            rows={latent.map(({ box, portName, portNum }) => {
              const full = box.id.split(":")[1];
              return {
                box: <Link id={box.id}>{box.name}</Link>,
                port: <code>{portName} :{portNum}</code>,
                actions: canExpose ? (
                  <Button
                    size="xs" variant="secondary"
                    onClick={() => run(`/boxes/${full}/ports`, `Exposed ${portName} (:${portNum}) on ${box.name}.`, { name: portName, port: portNum })}
                  >
                    Expose
                  </Button>
                ) : null,
              };
            })}
          />
        </section>
      ) : null}
    </div>
  );
}

const Problem = ({ texts }) => texts?.map((text) => (
  <span key={text} className="problem"><Badge tone="alert">Problem</Badge> <span className="words">{text}</span></span>
));

function List() {
  const { graph, found, name, kindOf } = useContext(View);
  const leadsTo = (node) => {
    const outgoing = graph.edges.filter((e) => e.from === node.id);
    if (outgoing.length === 0) return null;
    return (
      <div className="leads-list">
        {outgoing.map((edge) => {
          const targetKind = kindOf(edge.to);
          return (
            <div key={edge.to} className="leads-item">
              {targetKind ? <Icon name={iconOf(targetKind)} /> : null}
              <span>
                <Link id={edgeID(edge)}>{{ member: "in", missing: "no route to" }[edge.kind] ?? "to"} {name(edge.to)}</Link>
                {edge.names ? <> <code>{edge.names.map(portText).join(", ")}</code></> : null}
                <Problem texts={edge.problems} />
              </span>
            </div>
          );
        })}
      </div>
    );
  };
  return (
    <div className="list">
      {KINDS.map(({ kind, title, icon }) => {
        const nodes = graph.nodes.filter((n) => n.kind === kind && found.has(n.id));
        return nodes.length === 0 ? null : (
          <section key={kind}>
            <h2 className="cy-mark"><Icon name={icon} /> {title}</h2>
            <Table
              label={title}
              columns={[{ key: "name", label: "Name", width: "20%" }, { key: "state", label: "State", width: "40%" }, { key: "to", label: "Leads to" }]}
              rows={nodes.map((node) => ({
                name: <Link id={node.id}>{node.name}</Link>,
                state: <>{describe(node)}<Problem texts={node.problems} /></>,
                to: leadsTo(node),
              }))}
            />
          </section>
        );
      })}
      {found.size === 0 ? <p>Nothing matches.</p> : null}
    </div>
  );
}

const Rows = ({ title, rows }) => (rows?.length ? (
  <section className={`details__section details__section--${title.toLowerCase()}`}>
    <h3 className="cy-mark">{title}</h3>
    <Table
      label={title} columns={[{ key: "key", label: "Name", code: true }, { key: "value", label: "Value", code: true }]}
      rows={rows.map(({ key, value }) => ({ key, value }))}
    />
  </section>
) : null);

const Edges = ({ title, edges, end }) => {
  const { name, kindOf } = useContext(View);
  return edges.length ? (
    <section className="details__section">
      <h3 className="cy-mark">{title}</h3>
      <div className="edge-list">
        {edges.map((edge) => {
          const targetKind = kindOf(edge[end]);
          return (
            <div key={edgeID(edge)} className="edge-item">
              <div className="edge-item__head">
                {targetKind ? <Icon name={iconOf(targetKind)} /> : null}
                <Link id={edgeID(edge)}>{name(edge[end])}</Link>
              </div>
              <Names edge={edge} />
            </div>
          );
        })}
      </div>
    </section>
  ) : null;
};

function BoxMetrics({ node }) {
  const m = boxMetrics(node);
  if (!m) return null;
  const { mem } = m;
  return (
    <section className="details__section">
      <h3 className="cy-mark">Metrics</h3>
      <div className="box-metrics">
        <div className="box-metric" title={`1m / 5m / 15m: ${m.load.all}`}>
          <Metric label="Load" value={m.load.value} percent={m.load.pct} tone={m.load.tone} />
          <span className="box-metric__sub">{m.load.all}</span>
        </div>
        <div className={`box-metric box-metric--${mem.tone}`} title={memTitle(mem)}>
          <div className="cy-metric">
            <span>Memory</span>
            <MemBar mem={mem} />
            <span className="cy-metric__value">{formatBytes(mem.inUse)} / {formatBytes(mem.total)}</span>
          </div>
          {mem.detailed ? (
            <div className="mem-legend">
              {mem.parts.map((p) => (
                <span key={p.key} className="mem-legend__item"><i className={`seg-bar__${p.key}`} />{p.label} {formatBytes(p.bytes)}</span>
              ))}
              <span className="mem-legend__avail">Available {formatBytes(mem.avail)}</span>
            </div>
          ) : null}
        </div>
        {m.disks.map((d) => (
          <Metric key={d.name} label={d.name === "root" ? "Disk" : `${d.name} disk`} value={`${formatBytes(d.used)} / ${formatBytes(d.size)}`} percent={d.pct} tone={d.tone} />
        ))}
      </div>
    </section>
  );
}

const DETAILS_WIDTH_KEY = "cradle-panel-details-width";
const DETAILS_DEFAULT_WIDTH = 420;
const DETAILS_MIN_WIDTH = 320;
const DETAILS_PORTAL_MIN_WIDTH = 600;
const DETAILS_MAIN_MIN_WIDTH = 240;

function readDetailsWidth() {
  try {
    const n = Number(localStorage.getItem(DETAILS_WIDTH_KEY));
    if (Number.isFinite(n) && n >= DETAILS_MIN_WIDTH) return n;
  } catch {
    // Default width below.
  }
  return DETAILS_DEFAULT_WIDTH;
}

// Details shows the selected node or edge.
function Details() {
  const { graph, selected, select, name } = useContext(View);
  const node = graph.nodes.find((n) => n.id === selected);
  const edge = graph.edges.find((e) => edgeID(e) === selected);
  const [width, setWidth] = useState(readDetailsWidth);
  const [resizing, setResizing] = useState(false);
  const top = useRef(null);
  const opener = useRef(null); // element to restore focus to on close
  useEffect(() => {
    const at = document.activeElement;
    if (!top.current) {
      opener.current = null;
      return;
    }
    if (at !== document.body && !top.current.contains(at)) opener.current = at;
    top.current.focus();
  }, [selected]);
  const close = () => {
    opener.current?.focus();
    select(null);
  };
  if (!node && !edge) return null;
  const minWidth = node?.kind === "portal" ? DETAILS_PORTAL_MIN_WIDTH : DETAILS_MIN_WIDTH;
  const effectiveWidth = Math.max(minWidth, width);
  const onDragStart = (e) => {
    e.preventDefault();
    const startX = e.clientX;
    const startW = e.currentTarget.parentElement.offsetWidth;
    const max = Math.max(DETAILS_MIN_WIDTH, window.innerWidth - DETAILS_MAIN_MIN_WIDTH);
    const min = Math.min(minWidth, max);
    let next = startW;
    let moved = false;
    setResizing(true);
    const move = (ev) => {
      moved = true;
      next = Math.min(max, Math.max(min, startW + (startX - ev.clientX)));
      setWidth(next);
    };
    const up = () => {
      setResizing(false);
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", up);
      window.removeEventListener("pointercancel", up);
      if (!moved) return;
      try {
        localStorage.setItem(DETAILS_WIDTH_KEY, String(Math.round(next)));
      } catch {
        // Width resets on reload.
      }
    };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", up);
    window.addEventListener("pointercancel", up);
  };
  const { problems } = node ?? edge;
  return (
    <aside
      className={`details${resizing ? " details--resizing" : ""}`}
      style={{ "--details-width": `${effectiveWidth}px` }}
      aria-label="Details"
      ref={top}
      tabIndex={-1}
    >
      <div className="details__grip" role="separator" aria-orientation="vertical" aria-label="Resize details panel" onPointerDown={onDragStart} />
      <div className="details__scroll">
        <Box
          bar tone={problems ? "alert" : "neutral"} status={problems ? "Problem" : node?.status ?? ""} code={node?.kind ?? edge.kind}
          title={node ? node.name : `${name(edge.from)} to ${name(edge.to)}`} onClose={close}
        >
          {node ? (
            <div className="details__head">
              <p className="details__summary">{describe(node)}</p>
              <Actions node={node} />
            </div>
          ) : null}
          {problems?.map((text) => <p key={text} className="words">{text}</p>)}
          {node ? (
            <>
              {node.kind === "box" ? <BoxMetrics node={node} /> : null}
              {node.kind === "portal" ? <PortalPolicy node={node} /> : null}
              <Rows title="Units" rows={node.units} />
              <Edges title="Leads to" edges={graph.edges.filter((e) => e.from === node.id)} end="to" />
              {node.kind === "box" ? <BoxPorts node={node} /> : null}
              {node.kind === "box" ? <Slots node={node} /> : null}
              {node.kind === "box" ? graph.edges.filter((e) => e.kind === "member" && e.from === node.id).map(({ to }) => (
                <Edges key={to} title={`Routes of network ${name(to)}`} edges={graph.edges.filter((e) => e.kind === "route" && e.from === to)} end="to" />
              )) : null}
              <Edges title="Reached from" edges={graph.edges.filter((e) => e.to === node.id)} end="from" />
              <Rows title="Settings" rows={node.settings} />
            </>
          ) : (
            <>
              <p><Link id={edge.from}>{name(edge.from)}</Link> {edge.kind === "member" ? "is in" : "to"} <Link id={edge.to}>{name(edge.to)}</Link></p>
              <Names edge={edge} />
            </>
          )}
        </Box>
      </div>
    </aside>
  );
}

const Problems = ({ all }) => (all.length === 0 ? null : (
  <details className="problems" open>
    <summary className="cy-mark"><Icon name="alert" /> {count(all.length)} {all.length === 1 ? "problem" : "problems"}</summary>
    <Table
      label="Problems" columns={[{ key: "where", label: "Where", width: "25%" }, { key: "text", label: "Problem" }]}
      rows={all.map(({ id, label, text }) => ({ where: id ? <Link id={id}>{label}</Link> : "daemon", text: <span className="words">{text}</span> }))}
    />
  </details>
));

const count = (n) => String(n).padStart(2, "0");

const VIEWS = [{ value: "graph", label: "Graph" }, { value: "list", label: "List" }, { value: "ports", label: "Ports" }, { value: "secrets", label: "Secrets" }];

// The themes this build has, the host's default first.
const BRANDS = [...document.querySelectorAll("template.brand")].map((t) => ({ ...t.dataset, logo: t.innerHTML }));
const MODES = [{ id: "dark", hint: "Dark ground" }, { id: "light", hint: "Light ground" }];

// usePreference is an attribute of <html> which this browser keeps.
function usePreference(attribute, key, values) {
  const [value, setValue] = useState(() => {
    let saved;
    try {
      saved = localStorage.getItem(key);
    } catch {
      // No storage: the page's own.
    }
    const next = values.includes(saved) ? saved : document.documentElement.getAttribute(attribute);
    document.documentElement.setAttribute(attribute, next); // before the first paint of the panel
    return next;
  });
  const choose = (next) => {
    document.documentElement.setAttribute(attribute, next);
    setValue(next);
    window.dispatchEvent(new Event("themechange"));
    try {
      localStorage.setItem(key, next);
    } catch {
      // It applies until the page is reloaded.
    }
  };
  return [value, choose];
}

function Choices({ label, value, choose, options }) {
  return (
    <fieldset className="choices">
      <legend className="cy-mark">{label}</legend>
      {options.map((o) => (
        <label key={o.id} className="choice">
          <input type="radio" name={label} checked={value === o.id} onChange={() => choose(o.id)} />
          <span className="choice__swatch" data-brand={o.brand} data-theme={o.mode} aria-hidden="true"><span /></span>
          <span className="choice__name">{o.name}</span>
          <span className="choice__hint">{o.hint}</span>
        </label>
      ))}
    </fieldset>
  );
}

// Settings holds what this browser keeps for itself, and the daemon's version.
function Settings({ brand, setBrand, mode, setMode, version, close }) {
  return (
    <Modal open onClose={close} size="m" title="Settings" code="This browser" footer={<Button onClick={close} data-autofocus="">Done</Button>}>
      {BRANDS.length > 1 ? (
        <Choices label="Theme" value={brand.id} choose={setBrand} options={BRANDS.map((b) => ({ id: b.id, brand: b.id, mode, name: b.name, hint: b.wordmark }))} />
      ) : null}
      <Choices label="Mode" value={mode} choose={setMode} options={MODES.map((m) => ({ ...m, brand: brand.id, mode: m.id, name: brand[m.id] }))} />
      {version ? (
        <div className="settings__version">
          <span className="cy-mark">Daemon</span>
          <code>{version}</code>
        </div>
      ) : null}
    </Modal>
  );
}

// Bar shows problem counts and running box/service totals.
function Bar({ graph, at, problems, onSettings }) {
  const running = (kind) => {
    const all = graph.nodes.filter((n) => n.kind === kind && n.status);
    return `${count(all.filter((n) => n.status === "running").length)}/${count(all.length)}`;
  };
  return (
    <StatusBar
      label="Status"
      left={[
        <Metric label="Problems" value={count(problems)} tone={problems ? "alert" : undefined} />,
        <Metric label="Boxes running" value={running("box")} />,
        <Metric label="Services running" value={running("service")} />,
      ]}
      right={[
        <Metric label="Updated" value={at.toLocaleTimeString("en-GB")} />,
        <Button size="xs" variant="ghost" onClick={onSettings}>Settings</Button>,
      ]}
    />
  );
}

function Panel() {
  const [tenant, setTenant] = useState(() => new URLSearchParams(location.search).get("tenant") ?? "");
  const [view, setView] = useState(() => (matchMedia("(max-width: 800px)").matches ? "list" : "graph"));
  const [search, setSearch] = useState("");
  const [selected, select] = useState(null);
  const { graph, at, error, reload } = useGraph(tenant);
  const [dialog, setDialog] = useState(null); // active dialog component (Is) and props
  const [note, setNote] = useState(null); // status banner for the last action
  const [shell, setShell] = useState(null); // { id: fullBoxName, name: shortBoxName }
  const [settings, setSettings] = useState(false);
  const [brandID, setBrand] = usePreference("data-brand", "cradle.theme", BRANDS.map((b) => b.id));
  const [mode, setMode] = usePreference("data-theme", "cradle.mode", MODES.map((m) => m.id));
  const brand = BRANDS.find((b) => b.id === brandID);
  const removed = useRef(false);
  const main = useRef(null);
  const bar = useRef(null);
  const finish = (failure, text, active) => {
    if (active) {
      removed.current = !!(active.remove || active.gone);
      setDialog((cur) => (cur === active ? null : cur));
    }
    setNote(failure ? { tone: "alert", label: { 409: "Not saved", 500: "Not applied" }[failure.code] ?? "Failed", text: failure.message } : text && { tone: "info", label: "Done", text });
    reload();
  };
  useEffect(() => {
    if (dialog || !removed.current) return;
    removed.current = false;
    (document.querySelector(".details") ?? main.current)?.focus(); // previous trigger button was removed
  }, [dialog]);
  const run = (path, text, body) => post(path, body).then(() => finish(null, text), finish);

  const shown = useMemo(() => {
    if (!graph) return null;
    const names = new Map(graph.nodes.map((n) => [n.id, n.name]));
    const kinds = new Map(graph.nodes.map((n) => [n.id, n.kind]));
    const found = matches(graph, search);
    const exists = names.has(selected) || graph.edges.some((e) => edgeID(e) === selected);
    // Without a selection, an edge is lit if both of its ends are.
    const lit = exists ? connected(graph, selected)
      : new Set([...found, ...graph.edges.filter((e) => found.has(e.from) && found.has(e.to)).map(edgeID)]);
    const open = (Is, props) => setDialog({ Is, graph, ...props });
    const runAction = (node, action) => {
      const [kind, name] = node.id.split(":");
      const box = kind === "box";
      const path = box ? "boxes" : "services";
      const dialogs = {
        shell: () => setShell({ id: name, name: node.name }),
        route: () => open(RouteDialog, { from: node.id }),
        edit: () => open(box ? BoxDialog : ServiceDialog, { node }),
        remove: () => open(box ? RemoveBox : kind === "portal" ? RemovePortal : RemoveService, { node, remove: true }),
      };
      if (dialogs[action]) dialogs[action]();
      else run(`/${path}/${name}/${action}`, `${node.name}: ${action} requested.`);
    };
    return {
      graph, search, found, lit, selected: exists ? selected : null, select,
      name: (id) => names.get(id), kindOf: (id) => kinds.get(id), run, open, runAction,
    };
  }, [graph, search, selected]);

  useEffect(() => {
    if (!shown) return;
    const onKey = (e) => {
      if (e.ctrlKey && e.key === "`" && shell) {
        e.preventDefault();
        setShell(null);
        return;
      }
      if (dialog || settings || takesKeys(e)) return;
      if (e.key === "Escape") {
        if (shown.selected) {
          e.preventDefault();
          select(null);
        }
        return;
      }
      if (e.key === "/") {
        e.preventDefault();
        bar.current?.querySelector("input[type=search]").focus();
        return;
      }
      const node = shown.selected && graph.nodes.find((n) => n.id === shown.selected);
      if (!node?.actions) return;
      if (e.key === "t" && node.kind === "box" && node.status === "running") {
        e.preventDefault();
        shown.runAction(node, "shell");
      } else if (e.key === "e" && node.actions.includes("edit")) {
        e.preventDefault();
        shown.runAction(node, "edit");
      } else if (e.key === "r" && node.actions.includes("route")) {
        e.preventDefault();
        shown.runAction(node, "route");
      } else if (e.key === "Delete" && node.actions.includes("remove")) {
        e.preventDefault();
        shown.runAction(node, "remove");
      }
    };
    window.addEventListener("keydown", onKey, true); // before an open menu closes
    return () => window.removeEventListener("keydown", onKey, true);
  }, [shown, graph, dialog, settings, shell]);

  useEffect(() => {
    if (!shown || !selected || shown.selected) return;
    select(null); // it no longer exists
    if (document.activeElement === document.body) main.current?.focus();
  }, [shown, selected]);

  const all = graph ? problems(graph) : [];
  const newItems = useMemo(() => {
    if (!graph) return [];
    const items = [{ value: "box", label: "Box" }, { value: "portal", label: "Portal" }];
    if (graph.types) items.push({ value: "service", label: "Service" });
    if (graph.secrets || graph.credentials) {
      items.push({ divider: true });
      if (graph.secrets) items.push({ value: "secret", label: "Secret" });
      if (graph.credentials) items.push({ value: "credential", label: "Credential" });
    }
    return items;
  }, [graph]);
  const openNew = (kind) => {
    const dialogs = { box: BoxDialog, portal: PortalDialog, service: ServiceDialog, secret: SecretDialog, credential: CredentialDialog };
    if (dialogs[kind]) shown.open(dialogs[kind], {});
  };
  const find = (text) => {
    select(null); // so that the graph shows what the search finds
    setSearch(text);
  };
  const show = (next) => {
    history.replaceState(null, "", `?${new URLSearchParams({ tenant: next })}`);
    select(null);
    setShell(null);
    setNote(null);
    setTenant(next);
  };
  return (
    <>
      <header className="cy-topbar bar" ref={bar}>
        <h1><a className="cy-topbar__name" href={PATH} dangerouslySetInnerHTML={{ __html: brand.logo }} /></h1>
        {graph?.tenants.length > 1 ? (
          <Select aria-label="Tenant" block={false} value={graph.tenant} onChange={show} options={graph.tenants.map((t) => ({ value: t, label: t }))} />
        ) : null}
        <Tabs label="View" indexed={false} value={view} onChange={setView} items={VIEWS.filter((v) => v.value !== "secrets" || graph?.secrets || graph?.credentials)} />
        {graph ? <Menu label="New" size="s" variant="primary" items={newItems} onSelect={openNew} /> : null}
        <InputGroup>
          <Addon><Icon name="search" /></Addon>
          <Input type="search" aria-label="Search" placeholder="Search (/)" value={search} onChange={(e) => find(e.target.value)} />
        </InputGroup>
      </header>
      {error ? <div className="failed" role="alert"><Notice tone="caution" label={graph ? "Out of date" : "Failed"}>{error}</Notice></div> : null}
      {note ? (
        <div className="failed" role="status">
          <Notice tone={note.tone} label={note.label}>
            <div className="notice-row">
              <p>{note.text}</p>
              <Button size="xs" variant="ghost" onClick={() => setNote(null)}>Close</Button>
            </div>
          </Notice>
        </div>
      ) : null}
      {shown ? (
        <View.Provider value={shown}>
          <Problems all={all} />
          <div className="split">
            <main className={view === "graph" ? "graph" : undefined} ref={main} tabIndex={-1}>
              <div role="tabpanel" aria-label={VIEWS.find((v) => v.value === view).label}>
                {view === "secrets" ? <SecretsView />
                  : graph.nodes.length === 0 ? <p className="empty">This tenant has no networks, services or boxes yet.</p>
                  : view === "graph" ? <Flow key={graph.tenant} /> : view === "ports" ? <Ports /> : <List />}
              </div>
            </main>
            <Details />
          </div>
          {shell ? <TerminalPanel key={shell.id} box={shell.id} label={shell.name} onClose={() => setShell(null)} /> : null}
          <Bar graph={graph} at={at} problems={all.length} onSettings={() => setSettings(true)} />
          {dialog ? <dialog.Is {...dialog} close={() => setDialog(null)} saved={(failure, text) => finish(failure, text, dialog)} /> : null}
          {settings ? <Settings brand={brand} setBrand={setBrand} mode={mode} setMode={setMode} version={graph.version} close={() => setSettings(false)} /> : null}
        </View.Provider>
      ) : error ? null : <div className="empty"><Loader label="Loading" /></div>}
    </>
  );
}

createRoot(document.getElementById("panel")).render(<Panel />);
