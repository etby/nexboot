// 后端客户机状态只有在线、离线（旧数据的 unknown 按离线），没有电源和负载字段，页面不做这些显示。
import React from 'react';
import { Icons } from '../icons.jsx';
import { useStore } from '../store.jsx';
import { Modal, useConfirm } from '../overlay.jsx';
import { Field, Select, TableState, SearchBox, SegFilter, Pager } from '../primitives.jsx';
import { api, downloadRaw } from '../../lib/api.js';
import { redName, fmtCap, normMac, fmtMac } from '../../lib/format.js';
import { useResource, useMutation, usePolling, usePaged } from '../../lib/hooks.js';
import { InstallationDetails, InstallationPhase } from '../installation.jsx';
const { useState, useEffect, useRef } = React;

const STATE = {
  online:  { t: "在线", c: "emerald", dot: "live" },
  offline: { t: "离线", c: "",        dot: "idle" },
  // 外部分组的系统盘在 TrueNAS 上，NexBoot 看不到 iSCSI 会话，不能断言在线或离线。
  external: { t: "不可观测", c: "",   dot: "idle" },
  // ISO 安装借用期间开机走安装，在线离线会随安装阶段来回跳，统一显示安装中。
  installing: { t: "安装中", c: "cyan", dot: "cyan" },
};
// 只有在线、离线两种：没连过的（旧数据里的 unknown）就是离线。
const stateOf = (t) => (t?.State === "online" ? "online" : "offline");
const terminalName = (t) => String(t?.Name || t?.name || "").trim();
const terminalTitle = (t) => terminalName(t) || t?.ID || "—";
const terminalForm = (t) => ({
  id: t.ID,
  name: terminalName(t),
  // 和别处一样按冒号分隔显示，保存时由后端规范化。
  mac: fmtMac(t.MAC),
  ip: t.IP,
  group_id: t.GroupID,
  is_super: t.IsSuper,
  state: t.State || "offline",
});
// 分组地址区间是 [StartIP, StartIP + ClientMax - 1]，与后端（assets/addresspool.go）一样按 uint32 算，
// 要跨字节进位，不能只加最后一段。
const ipToInt = (value) => {
  const parts = String(value || "").trim().split(".");
  if (parts.length !== 4) return null;
  let n = 0;
  for (const part of parts) {
    if (!/^\d{1,3}$/.test(part)) return null;
    const v = Number(part);
    if (v > 255) return null;
    n = n * 256 + v;
  }
  return n;
};
const intToIp = (n) => [n >>> 24, (n >>> 16) & 255, (n >>> 8) & 255, n & 255].join(".");
const ipRangeEnd = (startIP, max) => {
  const start = ipToInt(startIP);
  if (start === null || !max) return startIP || "—";
  return intToIp(start + Math.max(0, max - 1));
};
// 解析不了的输入不提示：合法性以后端为准，输入一半就报警只是噪音。
const ipInGroupPool = (ip, group) => {
  const n = ipToInt(ip);
  const start = ipToInt(group && group.StartIP);
  if (n === null || start === null || !(group && group.ClientMax)) return true;
  return n >= start && n <= start + group.ClientMax - 1;
};
const pad2 = (n) => String(n).padStart(2, "0");
const fmtTime = (iso) => {
  if (!iso) return "—";
  const d = new Date(iso);
  if (isNaN(d)) return "—";
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
};

function PageTerminals() {
  const store = useStore();
  const conf = useConfirm();
  const { route, goto } = store;

  const [view, setView] = useState("table");
  const [groupFilter, setGroupFilter] = useState(route.params.groupId || "all");
  const [stateFilter, setStateFilter] = useState("all");
  const [search, setSearch] = useState("");
  const [selectedIds, setSelectedIds] = useState([]);
  const [detailId, setDetailId] = useState(null);
  const [editId, setEditId] = useState(null);
  const [modal, setModal] = useState(null); // add | bulk-group | stopSuper
  const [form, setForm] = useState({});
  const fileRef = useRef(null);

  // 分开 settle：分组、镜像信息获取失败不能清空客户机列表。
  const { data, loading, error, reload: load } = useResource(async () => {
    const [tr, gr, ir, nr, sr, xr] = await Promise.allSettled([api.listTerminals(), api.listGroups(), api.listImages(), api.listClusterNodes(), api.listInstallations(), api.listExternalDisks()]);
    if (tr.status === "rejected") throw tr.reason;
    return {
      terminals: (tr.value && tr.value.items) || [],
      groups: gr.status === "fulfilled" ? (gr.value && gr.value.items) || [] : [],
      groupsFailed: gr.status === "rejected",
      images: ir.status === "fulfilled" ? (ir.value && ir.value.items) || [] : [],
      nodes: nr.status === "fulfilled" ? (nr.value && nr.value.items) || [] : [],
      installs: sr.status === "fulfilled" ? ((sr.value && sr.value.items) || []).filter(v => !["ready", "cancelled"].includes(v.phase)) : [],
      // 绑定列表失败只影响「已绑定」展示，不影响客户机本身；但不能把失败当成空列表，
      // 否则已绑定客户机会显示成「未绑定」，批量删除也看不到关机前提。
      externalDisks: xr.status === "fulfilled" ? (xr.value && xr.value.items) || [] : [],
      externalDisksFailed: xr.status === "rejected",
    };
  }, []);
  const terminals = (data && data.terminals) || [];
  const installByMac = Object.fromEntries(((data && data.installs) || []).map(v => [normMac(v.mac), v]));
  const installOf = (t) => installByMac[normMac(t.MAC)] || null;
  const installLock = (t) => installOf(t) && `正在安装镜像「${installOf(t).name}」，安装结束或放弃后可操作`;
  const groups = (data && data.groups) || [];
  const images = (data && data.images) || [];
  const nodes = (data && data.nodes) || [];
  const externalDiskByTerminal = Object.fromEntries(((data && data.externalDisks) || []).map(d => [d.TerminalID, d]));
  const externalDisksFailed = !!(data && data.externalDisksFailed);
  const groupsFailed = !!(data && data.groupsFailed);
  // 分组或绑定列表读取失败时状态未知，按“可能是外部且已绑定”的保守口径处理：
  // 宁可多提示一次关机，也不能在没确认的情况下让后端 release 一块可能在用的盘。
  const externalRisk = (t) => {
    if (!t) return false;
    if (groupsFailed || !groupById[t.GroupID]) return true;
    if (!groupIsExternal(t.GroupID)) return false;
    if (externalDisksFailed) return true;
    return !!externalDiskByTerminal[t.ID];
  };
  const groupById = Object.fromEntries(groups.map(g => [g.ID, g]));
  const groupIsExternal = (groupID) => groupById[groupID]?.BootMode === "external";
  // 外部分组的在线状态不可观测，不把 unknown 当成离线。
  const stateKey = (t) => (installOf(t) ? "installing" : groupIsExternal(t.GroupID) ? "external" : stateOf(t));
  // 机器慢时先看盘在哪台；放置自动分摊后猜不出来，所以多节点才显示这一列。
  const clustered = nodes.length > 1;
  const nodeLabel = (t) => {
    const id = t.StorageServerID;
    // 没记落点的是放置功能之前开过机的客户机；运维面对的是 VIP，不能显示成「本机」。
    if (!id) return "未记录";
    return (nodes.find(n => n.id === id) || {}).ip || id;
  };
  const { busy, run } = useMutation(store.toast);

  // 在线状态由服务端按 iSCSI 会话推出，需定时刷新；详情和编辑表单以 [t.ID, mode] 为 key，
  // 后台刷新不会冲掉正在编辑的内容。
  usePolling(load, { intervalMs: 15000 });

  useEffect(() => { if (route.params.groupId) setGroupFilter(route.params.groupId); }, [route.params.groupId]);

  const imageById = Object.fromEntries(images.map(i => [i.ID, i]));
  const imageNameOf = (groupId) => {
    const g = groupById[groupId];
    return (g && imageById[g.SystemImageID] && imageById[g.SystemImageID].Name) || "—";
  };

  const filtered = terminals.filter(t =>
    (groupFilter === "all" || t.GroupID === groupFilter) &&
    (stateFilter === "all" || stateKey(t) === stateFilter) &&
    (!search ||
      terminalTitle(t).toLowerCase().includes(search.toLowerCase()) ||
      t.ID.toLowerCase().includes(search.toLowerCase()) ||
      normMac(t.MAC).includes(normMac(search)) ||
      (t.IP || "").includes(search))
  );
  const stateCount = terminals.reduce((m, t) => ({ ...m, [stateKey(t)]: (m[stateKey(t)] || 0) + 1 }), {});
  useEffect(() => { if (route.params.terminalId) setDetailId(route.params.terminalId); }, [route.params.terminalId]);
  const detail = terminals.find(t => t.ID === detailId) || null;
  const editing = terminals.find(t => t.ID === editId) || null;

  // 「全选」只选当前页，批量操作不会碰到用户没看见的行。
  const paged = usePaged(filtered);
  const visible = view === "table" ? paged.rows : filtered;

  const toggleSel = (id) => setSelectedIds(prev => prev.includes(id) ? prev.filter(x => x !== id) : [...prev, id]);
  const selectAll = () => setSelectedIds(visible.map(t => t.ID));
  const clearSel = () => setSelectedIds([]);
  // 筛选、翻页、换条数或换视图后清空勾选，否则批量操作会碰到看不见的行。
  useEffect(() => { setSelectedIds([]); }, [groupFilter, stateFilter, search, paged.page, paged.size, view]);

  // ── 写操作 ────────────────────────────────────────────────────────────────
  const openDetail = (t) => setDetailId(t.ID);
  const openEdit = (t) => setEditId(t.ID);
  const openAdd = () => { setForm({ name: "", mac: "", ip: "", group_id: groups[0]?.ID || "" }); setModal("add"); };
  const saveAdd = async () => {
    if (!form.mac?.trim()) { store.toast("请输入 MAC 地址", "err"); return; }
    if (!form.group_id) { store.toast("请选择所属分组", "err"); return; }
    const ok = await run(() => api.createTerminal({
      name: form.name?.trim() || "",
      mac: form.mac.trim(),
      ip: form.ip?.trim() || "",
      group_id: form.group_id,
      is_super: false,
      state: "offline",
    }), "终端已添加", { reload: load, errMsg: "保存失败" });
    if (ok) setModal(null);
  };
  // 取消超管会当场删掉超管盘。按钮和编辑表单里改回普通是同一件事。
  const confirmDropSuper = (t) => conf.ask({ title: "取消超管", danger: true, confirmText: "丢弃改动",
    message: `取消后，「${terminalTitle(t)}」超管盘上未保存的改动将全部丢弃，且无法恢复。\n如需保留，请改用「关机后存还原点」。` });
  const saveEdit = async (next) => {
    if (!next.mac?.trim()) { store.toast("请输入 MAC 地址", "err"); return; }
    if (!next.group_id) { store.toast("请选择所属分组", "err"); return; }
    const before = terminals.find(x => x.ID === next.id);
    if (before?.IsSuper && !next.is_super && !(await confirmDropSuper(before))) return;
    // 已绑定（或状态未知的）外部客户机改 MAC 会换 Initiator IQN，但不会断开旧机器的 iSCSI 会话；
    // 外部客户机的状态不可观测，改 IP 或分组也可能断开正在运行的 iSCSI 会话。
    // 只有管理员实际确认关机后才把 confirm_offline=true 交给后端。
    const macConfirm = !!before && normMac(before.MAC) !== normMac(next.mac) && externalRisk(before);
    const sourceExternal = !!before && (groupIsExternal(before.GroupID) || groupsFailed || !groupById[before.GroupID]);
    const targetExternal = groupIsExternal(next.group_id) || groupsFailed || !groupById[next.group_id];
    const addressChanged = !!before && (before.IP !== (next.ip?.trim() || "") || before.GroupID !== next.group_id);
    const addressConfirm = addressChanged && (sourceExternal || targetExternal);
    if (macConfirm || addressConfirm) {
      const what = [macConfirm ? "MAC" : "", addressConfirm ? "IP 或分组" : ""].filter(Boolean).join("、");
      const accepted = await conf.ask({ title: `修改外部客户机的 ${what}`, danger: true, confirmText: "已关机，继续",
        message: `外部客户机的运行状态不可观测。修改 ${what} 可能改变 Initiator IQN 或地址，但不会断开原机器已建立的 iSCSI 会话。请先确认「${terminalTitle(before)}」已关机，并保证同一块盘不会被两台机器同时使用。` });
      if (!accepted) return;
    }
    const ok = await run(() => api.updateTerminal(next.id, {
      name: next.name?.trim() || "",
      mac: next.mac.trim(),
      ip: next.ip?.trim() || "",
      group_id: next.group_id,
      is_super: !!next.is_super,
      state: next.state || "offline",
      confirm_offline: macConfirm || addressConfirm,
    }), "终端已更新", { reload: load, errMsg: "保存失败" });
    // 后端因绑定状态变化拒绝时，刷新分组与绑定列表，下一次保存会重新要求确认。
    if (!ok) { await load(); return; }
    if (ok) setEditId(null);
  };

  const deleteOne = async (t) => {
    const external = groupIsExternal(t.GroupID);
    const mustConfirmOffline = externalRisk(t);
    // 分组或绑定状态未知时也要按外部风险提示，不能因为读不到分组就当成普通客户机。
    const ok = await conf.ask({ title: "删除终端", danger: true,
      message: mustConfirmOffline
        ? `请先确认客户机「${terminalTitle(t)}」已关机。确定删除「${terminalTitle(t)}」（${fmtMac(t.MAC)}）？${external ? "只删除 NexBoot 的登记，不会改动 TrueNAS 等外部存储上的系统盘。" : "如它使用外部系统盘，这里只删除 NexBoot 的登记；删除后无法恢复。"}`
        : external
          ? `确定删除「${terminalTitle(t)}」（${fmtMac(t.MAC)}）？只删除 NexBoot 的登记，不会改动 TrueNAS 等外部存储上的系统盘。`
          : `确定删除「${terminalTitle(t)}」（${fmtMac(t.MAC)}）？其克隆盘将一并清理。` });
    if (!ok) return;
    if (await run(() => api.deleteTerminal(t.ID, mustConfirmOffline), "终端已删除", { reload: load, errMsg: "删除失败" })) {
      if (detailId === t.ID) setDetailId(null);
      if (editId === t.ID) setEditId(null);
    } else {
      await load(); // 绑定状态可能在页面加载后变化，刷新后再次删除会重新提示
    }
  };
  const bulkDelete = async () => {
    const risky = new Set(selectedIds.filter(id => externalRisk(terminals.find(t => t.ID === id))));
    const ok = await conf.ask({ title: "批量删除终端", danger: true, confirmText: "删除",
      message: `将删除 ${selectedIds.length} 台终端，无法恢复。${risky.size ? "其中包含已绑定（或状态未知）外部系统盘的客户机，请先确认这些客户机已关机。绑定会随删除释放。" : ""}` });
    if (!ok) return;
    const errs = [];
    for (const id of selectedIds) { try { await api.deleteTerminal(id, risky.has(id)); } catch (e) { errs.push(id); } }
    store.toast(errs.length ? `完成，${errs.length} 台删除失败` : `已删除 ${selectedIds.length} 台`, errs.length ? "err" : "ok");
    clearSel(); await load();
  };
  const applyBulkGroup = async () => {
    if (!form.group_id) { store.toast("请选择目标分组", "err"); return; }
    // 外部客户机状态不可观测，移动会重新分配地址；目标或来源涉及外部分组时必须先确认关机。
    const external = (id) => groupIsExternal(id) || groupsFailed || !groupById[id];
    const needsConfirm = external(form.group_id) || selectedIds.some(id => external((terminals.find(t => t.ID === id) || {}).GroupID));
    if (needsConfirm) {
      const accepted = await conf.ask({ title: "移动外部客户机", danger: true, confirmText: "已关机，继续",
        message: `外部客户机的运行状态不可观测。移动会重新分配地址，正在运行的机器可能断开 iSCSI 会话并重启。请先确认这些客户机已关机。` });
      if (!accepted) return;
    }
    if (await run(() => api.moveTerminals({ terminal_ids: selectedIds, group_id: form.group_id, confirm_offline: needsConfirm }),
      `已移动 ${selectedIds.length} 台终端`, { reload: load, errMsg: "移动失败" })) {
      setModal(null); clearSel();
    }
  };

  const setSuper = async (t, enable) => {
    if (!enable && !(await confirmDropSuper(t))) return;
    return run(() => (enable ? api.enableSuper(t.ID) : api.disableSuper(t.ID)),
      enable ? "已设为超管机" : "已取消超管", { reload: load });
  };
  // 发布一块数据盘：只要一个名字。说明放在弹窗里，别塞进按钮或错误里。
  const openPublish = (t, disk) => {
    setForm({ id: t.ID, name: t.Name || t.MAC, disk_id: disk.disk_id, mount: disk.mount_target, written: disk.written, publish_name: "" });
    setModal("publish"); setDetailId(null);
  };
  const doPublish = async () => {
    if (!form.publish_name?.trim()) { store.toast("请填写还原点名称", "err"); return; }
    if (await run(() => api.publishDataDisk(form.id, { disk_id: form.disk_id, name: form.publish_name.trim() }),
      "发布任务已提交，客户机下次开机生效", { reload: load, errMsg: "发布失败" })) setModal(null);
  };
  const openStopSuper = (t) => {
    // 系统盘默认保存；分组数据盘加载后逐个列出，需单独勾选并填还原点名。
    setForm({ id: t.ID, name: t.Name || t.MAC, save_system: true, reduction_name: "", disks: [], saves: {} });
    setModal("stopSuper"); setDetailId(null);
    api.listGroupDisks(t.GroupID)
      .then(r => setForm(f => (f.id === t.ID ? { ...f, disks: (r && r.items) || [] } : f)))
      .catch(() => {});
  };
  const doStopSuper = async () => {
    // 机器还在线就别提交，否则后端等满两分钟才失败。读当前列表而不是打开弹窗时的快照，
    // 填名字期间机器可能已经关了。
    const live = terminals.find(t => t.ID === form.id);
    if (live && live.State === "online") {
      store.toast(`${form.name || "该超管机"}运行中，请先关机再保存`, "err");
      return;
    }
    const saveSystem = form.save_system !== false;
    const systemName = (form.reduction_name || "").trim();
    if (saveSystem && !systemName) { store.toast("请输入系统盘还原点名称", "err"); return; }
    const dataDisks = [];
    for (const d of form.disks || []) {
      const save = form.saves?.[d.ID];
      if (!save?.on) continue;
      const name = (save.name || "").trim();
      if (!name) { store.toast(`请输入数据盘 ${d.MountTarget} 的还原点名称`, "err"); return; }
      dataDisks.push({ disk_id: d.ID, reduction_name: name });
    }
    if (!saveSystem && !dataDisks.length) { store.toast("至少勾选一块盘保存，或用「取消超管」丢弃改动", "err"); return; }
    const body = { reduction_name: saveSystem ? systemName : "" };
    if (dataDisks.length) body.data_disks = dataDisks;
    if (await run(() => api.stopSuper(form.id, body), "存还原点任务已提交", { reload: load })) setModal(null);
  };
  const setDiskSave = (id, patch) => setForm(f => ({ ...f, saves: { ...(f.saves || {}), [id]: { ...((f.saves || {})[id] || {}), ...patch } } }));

  const doExport = async () => {
    try { await downloadRaw(await api.exportTerminals(groupFilter === "all" ? "" : groupFilter), "terminals.xlsx"); }
    catch (e) { store.toast(e.message || "导出失败", "err"); }
  };
  const doTemplate = async () => {
    try { await downloadRaw(await api.terminalTemplate(), "terminals-template.xlsx"); }
    catch (e) { store.toast(e.message || "下载失败", "err"); }
  };
  const doImport = async (file) => {
    const fd = new FormData(); fd.append("file", file);
    try {
      const r = await api.importTerminals(fd);
      const errN = (r.errors || []).length;
      store.toast(`导入完成 · 新增 ${r.created || 0}${errN ? ` · ${errN} 行失败` : ""}`, errN ? "err" : "ok");
      await load();
    } catch (e) { store.toast(e.message || "导入失败", "err"); }
  };

  // 计数只放在筛选下拉里，不再另起一排看似可点的标签重复同样的数字。
  const stateOptions = [
    { id: "all", label: "全部", n: terminals.length },
    { id: "online", label: "在线", n: stateCount.online || 0 },
    { id: "offline", label: "离线", n: stateCount.offline || 0 },
    ...(stateCount.external || stateFilter === "external" ? [{ id: "external", label: "不可观测", n: stateCount.external || 0 }] : []),
    ...(stateCount.installing || stateFilter === "installing" ? [{ id: "installing", label: "安装中", n: stateCount.installing || 0 }] : []),
  ];
  const filterActive = filtered.length !== terminals.length;
  const groupsForMode = (t) => groups.filter(g => (g.BootMode || "local") === (groupById[t.GroupID]?.BootMode || "local"));
  // 批量移动只列与所选客户机同启动方式的分组；跨 local/external 的移动后端也会拒绝。
  const bulkMode = (() => {
    const first = terminals.find(t => selectedIds.includes(t.ID));
    return (first && groupById[first.GroupID]?.BootMode) || "local";
  })();

  return (
    <div className="fade-in">
      {selectedIds.length > 0 && (
        <div className="card" style={{ padding: 10, marginBottom: 14, display: "flex", alignItems: "center", gap: 10, background: "var(--cyan-soft)", borderColor: "oklch(0.55 0.1 200 / 0.4)" }}>
          <span className="chip cyan">已选 {selectedIds.length}</span>
          <button className="btn" onClick={() => { setForm({ group_id: (groups.find(g => (g.BootMode || "local") === bulkMode) || {}).ID || "" }); setModal("bulk-group"); }}>切换分组</button>
          <button className="btn danger" onClick={bulkDelete}><Icons.Trash size={12}/> 删除</button>
          <button className="btn ghost" onClick={clearSel} style={{ marginLeft: "auto" }}>取消选择</button>
        </div>
      )}

      <div className="card" style={{ padding: 12, marginBottom: 14, display: "flex", flexDirection: "column", gap: 12 }}>
        <div style={{ display: "flex", alignItems: "center", gap: 10, flexWrap: "wrap" }}>
          <SegFilter value={stateFilter} onChange={setStateFilter} options={stateOptions}/>
          <select className="input" value={groupFilter} onChange={e => setGroupFilter(e.target.value)} style={{ width: 180 }}>
            <option value="all">全部分组</option>
            {groups.map(g => <option key={g.ID} value={g.ID}>{g.Name}</option>)}
          </select>
          <SearchBox value={search} onChange={setSearch} placeholder="搜索名称 / MAC / IP" width={260}/>
          {/* 只在有筛选时显示，否则没有新信息。 */}
          {filterActive && <span className="chip cyan">筛出 {filtered.length} / {terminals.length}</span>}
          <div style={{ marginLeft: "auto" }} className="seg">
            <button className={view === "grid" ? "on" : ""} onClick={() => setView("grid")}>矩阵</button>
            <button className={view === "table" ? "on" : ""} onClick={() => setView("table")}>列表</button>
          </div>
        </div>
        <div style={{ display: "flex", alignItems: "center", gap: 8, flexWrap: "wrap", borderTop: "1px solid var(--line-soft)", paddingTop: 10 }}>
          {/* 已有 15 秒轮询，手动刷新只留图标按钮，免得让人以为不点就不更新。 */}
          <button className="btn ghost icon" onClick={() => load()} title="立即刷新" aria-label="立即刷新"><Icons.Refresh size={13}/></button>
          <span style={{ fontSize: 12, color: "var(--fg-faint)" }}>在线状态由 iSCSI 会话判定 · 每 15 秒自动刷新</span>
          <div style={{ flex: 1 }}/>
          <input ref={fileRef} type="file" accept=".xlsx" style={{ display: "none" }} onChange={e => { const f = e.target.files?.[0]; if (f) doImport(f); e.target.value = ""; }}/>
          <div className="btn-group">
            <button className="btn" onClick={() => fileRef.current?.click()}><Icons.ArrowDn size={12}/> 导入</button>
            <button className="btn" onClick={doExport}><Icons.ArrowUp size={12}/> 导出</button>
            <button className="btn" onClick={doTemplate} title="下载导入用的 xlsx 模板">模板</button>
          </div>
          <button className="btn primary" onClick={openAdd}><Icons.Plus size={12}/> 添加终端</button>
        </div>
      </div>

      {view === "grid" ? (
        <div className="card" style={{ padding: 16 }}>
            {groups.filter(g => groupFilter === "all" || g.ID === groupFilter).map(g => {
              const cells = filtered.filter(t => t.GroupID === g.ID);
              if (cells.length === 0) return null;
              return (
                <div key={g.ID} style={{ marginBottom: 22 }}>
                  <div style={{ display: "flex", alignItems: "center", gap: 10, marginBottom: 10 }}>
                    {/* 不转大写：分组名是运维输入的数据，要原样显示。 */}
                    <span className="row" style={{ fontSize: 13, color: "var(--fg-mute)", fontWeight: 600, cursor: "pointer", gap: 2 }} onClick={() => goto("groups", { groupId: g.ID })} title="查看该分组">{g.Name}<Icons.Chevron size={11}/></span>
                    {g.BootMode === "external"
                      ? <span className="chip amber">外部 iSCSI · 状态不可观测</span>
                      : <span className="chip">{cells.filter(c => c.State === "online").length} / {cells.length} 在线</span>}
                    <div style={{ flex: 1, height: 1, background: "var(--line-soft)" }}/>
                  </div>
                  <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(150px, 1fr))", gap: 8 }}>
                    {cells.map(t => {
                      const st = STATE[stateKey(t)];
                      return (
                        <div key={t.ID} className={`tmcell s-${stateKey(t) === "external" ? "offline" : stateKey(t)}`}
                             onClick={(e) => { if (e.shiftKey) toggleSel(t.ID); else openDetail(t); }}
                             style={{ borderColor: detailId === t.ID ? "var(--cyan)" : selectedIds.includes(t.ID) ? "var(--violet)" : undefined,
                                      boxShadow: (detailId === t.ID || selectedIds.includes(t.ID)) ? `0 0 0 1px ${selectedIds.includes(t.ID) ? "var(--violet)" : "var(--cyan)"}` : undefined }}>
                          <div className="tmh">
                            <span className={`dot ${st.dot}`}/>
                            <span className="tmname" title={terminalTitle(t)}>{terminalTitle(t)}</span>
                            {t.IsSuper && <span className="chip violet" style={{ padding: "0 6px" }} title="超管机">SU</span>}
                          </div>
                          <div className="tmip">{t.IP || "—"}</div>
                          <div className="tmfoot">
                            <span>{fmtMac(t.MAC).split(":").slice(-3).join(":")}</span>
                            <span className="tmstate">{st.t}</span>
                          </div>
                        </div>
                      );
                    })}
                  </div>
                </div>
              );
            })}
            {!filtered.length && <div style={{ fontSize: 13, color: "var(--fg-faint)", textAlign: "center", padding: 24 }}>{loading ? "加载中…" : error ? `加载失败：${error}` : "暂无终端"}</div>}
            <div className="hint" style={{ marginTop: 8 }}>提示：Shift + 点击进行多选 · 单击查看详情</div>
        </div>
      ) : (
        <div className="card" style={{ padding: 0, overflow: "hidden" }}>
          <table className="t">
            <thead><tr>
              <th style={{ width: 36 }}><input type="checkbox" checked={visible.length > 0 && visible.every(t => selectedIds.includes(t.ID))} onChange={e => e.target.checked ? selectAll() : clearSel()}/></th>
              <th>终端</th><th>MAC</th><th>IP</th><th>分组</th><th>系统盘</th>{clustered && <th>节点</th>}<th>状态</th><th>最后心跳</th><th className="t-actions"></th>
            </tr></thead>
            <tbody>
              {visible.map(t => {
                const st = STATE[stateKey(t)];
                const locked = installLock(t);
                return (
                  <tr key={t.ID}>
                    <td><input type="checkbox" checked={selectedIds.includes(t.ID)} onChange={() => toggleSel(t.ID)} onClick={e => e.stopPropagation()}/></td>
                    {/* 不显示 t.ID：它就是 "terminal-" + 旁边一列的 MAC。 */}
                    <td onClick={() => openDetail(t)} style={{ cursor: "pointer" }} title="查看详情"><div style={{ display: "flex", alignItems: "center", gap: 8 }}>
                      <span style={{ fontWeight: 600 }}>{terminalTitle(t)}</span>
                      {t.IsSuper && <span className="chip violet" style={{ padding: "0 6px" }}>超管</span>}
                    </div></td>
                    <td className="mono muted" style={{ fontSize: 12 }}>{fmtMac(t.MAC)}</td>
                    <td className="mono">{t.IP || "—"}</td>
                    <td className="muted" style={{ cursor: "pointer" }} onClick={() => goto("groups", { groupId: t.GroupID })} title="跳转到该分组">{groupById[t.GroupID]?.Name || "—"}</td>
                    <td className="muted">{groupIsExternal(t.GroupID)
                      ? (externalDisksFailed
                        ? <span>外部 iSCSI · 绑定状态读取失败 <button className="btn" style={{ padding: "1px 6px" }} onClick={e => { e.stopPropagation(); load(); }}>重试</button></span>
                        : (externalDiskByTerminal[t.ID] ? "外部 iSCSI · 已绑定" : "外部 iSCSI · 未绑定"))
                      : imageNameOf(t.GroupID)}</td>
                    {clustered && <td className="mono muted" style={{ fontSize: 12 }}>{nodeLabel(t)}</td>}
                    {/* 状态只表示一次：圆点放在状态标签里，不在名称前重复。 */}
                    <td><span className={`chip ${st.c}`}><span className={`dot ${st.dot}`}/>{st.t}</span></td>
                    <td className="mono muted" style={{ fontSize: 12 }}>{groupIsExternal(t.GroupID) ? "—" : fmtTime(t.LastHeartbeatAt)}</td>
                    <td className="t-actions"><div>
                      <button className="btn" style={{ padding: "3px 8px" }} onClick={() => openDetail(t)}>详情</button>
                      <button className="btn" style={{ padding: "3px 8px" }} disabled={!!locked} title={locked || undefined} onClick={() => openEdit(t)}>编辑</button>
                      <button className="btn ghost icon danger" disabled={!!locked} onClick={() => deleteOne(t)} title={locked || "删除终端"} aria-label={`删除终端 ${terminalTitle(t)}`}><Icons.Trash size={12}/></button>
                    </div></td>
                  </tr>
                );
              })}
              <TableState colSpan={clustered ? 10 : 9} loading={loading && !terminals.length} error={error}
                empty={!visible.length}
                hint={terminals.length ? "没有匹配的终端 · 调整筛选或搜索条件" : "暂无终端 · 点右上角「添加终端」登记 MAC"}/>
            </tbody>
          </table>
          <Pager {...paged.pager}/>
        </div>
      )}

      {detail && <TerminalDetail key={detail.ID} t={detail} group={groupById[detail.GroupID]} images={images}
        install={installOf(detail)} onInstallChanged={load}
        imageName={imageNameOf(detail.GroupID)} onClose={() => setDetailId(null)} onDelete={() => deleteOne(detail)}
        onSuper={(en) => setSuper(detail, en)} onStopSuper={() => openStopSuper(detail)} onPublish={(d) => openPublish(detail, d)}/>}

      {editing && <TerminalEdit t={editing} groups={groupsForMode(editing)} busy={busy} onClose={() => setEditId(null)} onSave={saveEdit}/>}

      {/* 新增 / 编辑 */}
      <Modal open={modal === "add"} onClose={() => !busy && setModal(null)}
        title="添加终端"
        footer={<><button className="btn" disabled={busy} onClick={() => setModal(null)}>取消</button><button className="btn primary" disabled={busy} onClick={saveAdd}>{busy ? "保存中…" : "保存"}</button></>}>
        <Field label="终端名称"><input className="input" style={{ width: "100%" }} value={form.name || ""} onChange={e => setForm({ ...form, name: e.target.value })} placeholder="例如 前台-01"/></Field>
        <Field label="MAC 地址" required><input className="input mono" style={{ width: "100%" }} value={form.mac || ""} onChange={e => setForm({ ...form, mac: e.target.value })} placeholder="52:54:00:..."/></Field>
        <Field label="IP 地址" hint="留空由 DHCP 在分组网段内自动分配"><input className="input mono" style={{ width: "100%" }} value={form.ip || ""} onChange={e => setForm({ ...form, ip: e.target.value })} placeholder="192.168.10.x"/></Field>
        <Field label="所属分组" required>
          <Select value={form.group_id || ""} onChange={v => setForm({ ...form, group_id: v })} options={groups.length ? groups.map(g => ({ value: g.ID, label: g.Name })) : [{ value: "", label: "无可用分组" }]}/>
        </Field>
        {groupIsExternal(form.group_id) && (
          <div className="hint">该分组使用外部 iSCSI 系统盘。添加后到客户机详情为它绑定 Portal、Target IQN 与 LUN；未绑定时开机只显示配置提示。</div>
        )}
      </Modal>

      {/* 批量换组 */}
      <Modal open={modal === "bulk-group"} onClose={() => !busy && setModal(null)} title={`移动 ${selectedIds.length} 台终端到分组`}
        footer={<><button className="btn" disabled={busy} onClick={() => setModal(null)}>取消</button><button className="btn primary" disabled={busy} onClick={applyBulkGroup}>{busy ? "移动中…" : "应用"}</button></>}>
        <Field label="目标分组" required hint="移动后按新分组的网络与系统镜像于下次开机生效；本地镜像与外部 iSCSI 分组之间不能互相移动">
          <Select value={form.group_id || ""} onChange={v => setForm({ ...form, group_id: v })} options={groups.filter(g => (g.BootMode || "local") === bulkMode).map(g => ({ value: g.ID, label: g.Name }))}/>
        </Field>
      </Modal>

      {/* 数据盘在线发布 */}
      <Modal open={modal === "publish"} onClose={() => !busy && setModal(null)} title={`发布数据盘 ${form.mount || ""}`}
        footer={<><button className="btn" disabled={busy} onClick={() => setModal(null)}>取消</button><button className="btn primary" disabled={busy} onClick={doPublish}>{busy ? "发布中…" : "发布"}</button></>}>
        <div className="hint" style={{ marginBottom: 10 }}>
          发布期间该磁盘短暂脱机，无需关机。已开机的客户机下次开机生效。
        </div>
        <Field label="还原点名称" required hint={form.written ? `未发布改动 ${fmtCap(form.written)}` : ""}>
          <input className="input" style={{ width: "100%" }} autoFocus placeholder="例如 2026Q3-游戏更新"
            value={form.publish_name || ""} onChange={e => setForm({ ...form, publish_name: e.target.value })}/>
        </Field>
      </Modal>

      {/* 停止超管并存还原点 */}
      <Modal open={modal === "stopSuper"} onClose={() => !busy && setModal(null)} title="超管停机 · 存还原点"
        footer={<><button className="btn" disabled={busy} onClick={() => setModal(null)}>取消</button><button className="btn primary" disabled={busy} onClick={doStopSuper}>{busy ? "提交中…" : "保存还原点"}</button></>}>
        {(terminals.find(t => t.ID === form.id) || {}).State === "online" && (
          <div className="hint" style={{ marginBottom: 10, color: "var(--amber)" }}>
            该终端运行中，请先关机再保存。
          </div>
        )}
        {/* 一行说会发生什么，一行说会失去什么。 */}
        <div className="hint" style={{ marginBottom: 4 }}>勾选的磁盘保存为还原点并设为当前点，客户机下次开机生效。保存后该终端仍为超管机。</div>
        <div className="hint" style={{ marginBottom: 10, color: "var(--amber)" }}>未勾选的磁盘将丢弃本次改动。</div>
        <div className="row" style={{ gap: 8, alignItems: "center", marginBottom: 8 }}>
          <label className="row" style={{ gap: 6, width: 150, fontSize: 13, cursor: "pointer" }}>
            <input type="checkbox" checked={form.save_system !== false} onChange={e => setForm({ ...form, save_system: e.target.checked })} aria-label="保存系统盘"/>
            系统盘
          </label>
          <input className="input" style={{ flex: 1 }} disabled={form.save_system === false} value={form.reduction_name || ""} onChange={e => setForm({ ...form, reduction_name: e.target.value })} placeholder="2026Q2-update" aria-label="系统盘还原点名称"/>
        </div>
        {(form.disks || []).map(d => {
          const save = form.saves?.[d.ID] || {};
          return (
            <div key={d.ID} className="row" style={{ gap: 8, alignItems: "center", marginBottom: 8 }}>
              <label className="row" style={{ gap: 6, width: 150, fontSize: 13, cursor: "pointer" }}>
                <input type="checkbox" checked={!!save.on} onChange={e => setDiskSave(d.ID, { on: e.target.checked })} aria-label={`保存数据盘 ${d.MountTarget}`}/>
                数据盘 {d.MountTarget}
                <span className="meta" style={{ overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" }}>{images.find(i => i.ID === d.ImageID)?.Name || d.ImageID}</span>
              </label>
              <input className="input" style={{ flex: 1 }} disabled={!save.on} value={save.name || ""} onChange={e => setDiskSave(d.ID, { name: e.target.value })} placeholder="还原点名称" aria-label={`数据盘 ${d.MountTarget} 还原点名称`}/>
            </div>
          );
        })}
      </Modal>

      {conf.node}
    </div>
  );
}

// 详情和编辑是两个独立弹窗，互不切换，弹窗内容不会在用户眼前整体替换。
function TerminalModalTitle({ t, installing, external }) {
  const st = STATE[installing ? "installing" : external ? "external" : stateOf(t)];
  return (
    <div style={{ display: "flex", alignItems: "center", gap: 8 }}>
      <span className={`dot ${st.dot}`}/>
      <span>{terminalTitle(t)}</span>
      {/* 不显示 ID：t.ID 就是 "terminal-" + MAC，弹窗里已有 MAC。 */}
      {t.IsSuper && <span className="chip violet">超管机</span>}
    </div>
  );
}

function TerminalEdit({ t, groups, busy, onClose, onSave }) {
  const [form, setForm] = useState(terminalForm(t));
  // 只以 ID 为依赖：15 秒后台刷新不能冲掉正在编辑的内容。
  useEffect(() => { setForm(terminalForm(t)); }, [t.ID]);

  // 留空：同组保持原 IP，换组由后端在新组分配。原 IP 不在新组网段内就清空，回到原组再填回。
  const changeGroup = (groupID) => {
    let ip = form.ip;
    if (!ip?.trim() || ip === t.IP) {
      const g = groups.find(x => x.ID === groupID);
      ip = groupID === t.GroupID || (t.IP && ipInGroupPool(t.IP, g)) ? t.IP : "";
    }
    setForm({ ...form, group_id: groupID, ip });
  };
  const formGroup = groups.find(g => g.ID === form.group_id) || null;
  const external = formGroup?.BootMode === "external";
  const ipOutOfPool = !!form.ip?.trim() && formGroup && !ipInGroupPool(form.ip, formGroup);
  const ipHint = ipOutOfPool ? (
    <span style={{ color: "var(--amber)" }}>
      不在「{formGroup.Name}」网段 {formGroup.StartIP} → {ipRangeEnd(formGroup.StartIP, formGroup.ClientMax)} 内，保存会被拒绝
    </span>
  ) : form.group_id !== t.GroupID
    ? "留空将在新分组网段内自动分配；填写时需落在该网段内"
    : "留空保持当前 IP；填写时需落在所属分组网段内";

  return (
    <Modal open onClose={() => !busy && onClose()} size="lg" title={<TerminalModalTitle t={t}/>}
      footer={<>
        <button className="btn" disabled={busy} onClick={onClose}>取消</button>
        <button className="btn primary" disabled={busy} onClick={() => onSave(form)}>{busy ? "保存中…" : "保存"}</button>
      </>}>
      <Field label="终端名称"><input className="input" style={{ width: "100%" }} value={form.name || ""} onChange={e => setForm({ ...form, name: e.target.value })} placeholder="例如 前台-01"/></Field>
      <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(220px, 1fr))", gap: 12 }}>
        <Field label="MAC 地址" required hint={external ? "修改 MAC 会改变 Initiator IQN，需同步更新 TrueNAS 上的访问控制" : undefined}><input className="input mono" style={{ width: "100%" }} value={form.mac || ""} onChange={e => setForm({ ...form, mac: e.target.value })}/></Field>
        <Field label="IP 地址" hint={ipHint}><input className="input mono" style={{ width: "100%" }} value={form.ip || ""} onChange={e => setForm({ ...form, ip: e.target.value })} placeholder={t.IP || "192.168.10.x"}/></Field>
      </div>
      <Field label="所属分组" required>
        <Select value={form.group_id || ""} onChange={changeGroup} options={groups.map(g => ({ value: g.ID, label: g.Name }))}/>
      </Field>
      {!external && (
        <Field label="终端类型" helpInline
          help="超管机用于修改镜像内容，保存的还原点对同组客户机下次开机生效"
          hint={t.State === "online" ? "终端运行中，关机后可切换" : "同一配置同时只能有一台超管机"}>
          <div className="seg" style={{ width: "fit-content" }}>
            <button type="button" disabled={t.State === "online"} className={!form.is_super ? "on" : ""} onClick={() => setForm({ ...form, is_super: false })}>普通终端</button>
            <button type="button" disabled={t.State === "online"} className={form.is_super ? "on" : ""} onClick={() => setForm({ ...form, is_super: true })}>超管机</button>
          </div>
        </Field>
      )}
    </Modal>
  );
}

function TerminalDetail({ t, group, images, imageName, install, onInstallChanged, onClose, onDelete, onSuper, onStopSuper, onPublish }) {
  const external = group?.BootMode === "external";
  // 外部分组没有本地身份层与机型记录，调用这些接口只会得到拒绝；不请求也不显示。
  const modelRes = useResource(() => (external ? Promise.resolve(null) : api.terminalModel(t.ID)), [t.ID, external]);
  const identityRes = useResource(() => (external ? Promise.resolve(null) : api.terminalIdentity(t.ID)), [t.ID, external]);
  usePolling(modelRes.reload, { intervalMs: 5000 });
  usePolling(identityRes.reload, { intervalMs: 5000 });
  const next = identityRes.data?.next_boot;
  // 安装列表读不到时仍以启动预期为准，冲突操作照样锁住。
  const installID = install?.id || (next?.kind === 'install' ? next.install_id : '');
  const installing = !!installID;
  const [installOpen, setInstallOpen] = useState(false);
  const st = STATE[installing ? "installing" : external ? "external" : stateOf(t)];
  const hasWindowsPoint = !external && !t.IsSuper && !['linux', 'super', 'unconfigured'].includes(next?.reason) && !!modelRes.data?.config_id && !!modelRes.data?.reduction_id;
  const maintenanceTarget = !external && ['winpe', 'wait'].includes(next?.kind) && (next.mode === 'adapt' || next.reason === 'pending_adapt');
  const systemImageID = next?.image_id || (maintenanceTarget ? '' : group?.SystemImageID);
  const systemConfigID = next?.config_id || (maintenanceTarget ? '' : group?.SystemConfigID);
  const { data: diskData, loading: disksLoading } = useResource(
    () => (group?.ID && !external ? api.listGroupDisks(group.ID) : Promise.resolve({ items: [] })),
    [group?.ID, external],
  );
  const disks = (diskData && diskData.items) || [];
  // 外部分组每台客户机到 TrueNAS 的绑定；详情里查看并修改。
  const { data: externalDisk, loading: externalDiskLoading, error: externalDiskError, reload: reloadExternalDisk } = useResource(
    () => (external ? api.getTerminalExternalDisk(t.ID) : Promise.resolve(null)),
    [t.ID, external],
  );
  // 超管机的数据盘要显示：当前发布点、还有多少改动没发布。
  const { data: superDiskData } = useResource(
    () => (t.IsSuper ? api.superDisks(t.ID) : Promise.resolve({ items: [] })),
    [t.IsSuper, t.ID],
  );
  const superDisks = (superDiskData && superDiskData.items) || [];
  const imageNameById = (id) => images.find(i => i.ID === id)?.Name || id || "—";
  // 以实际启动目标取业务名称；维护目标缺失时不冒用分组配置。
  const { data: nameData } = useResource(async () => {
    if (external || !systemImageID) return null;
    const [cfgs, reds] = await Promise.allSettled([
      api.listConfigs(systemImageID),
      systemConfigID ? api.listReductions(systemConfigID) : Promise.resolve(null),
    ]);
    const items = (r) => (r.status === "fulfilled" && r.value && r.value.items) || [];
    return {
      configs: Object.fromEntries(items(cfgs).map(c => [c.ID, c.Name])),
      reductions: Object.fromEntries(items(reds).map(rp => [rp.ID, redName(rp)])),
      current: items(cfgs).find(c => c.ID === systemConfigID)?.DefaultReductionID,
      latest: items(reds).filter(r => r.Status === 'ready').sort((a, b) => (Date.parse(b.CreatedAt) || 0) - (Date.parse(a.CreatedAt) || 0))[0]?.ID,
    };
  }, [systemImageID, systemConfigID, next?.reduction_id, external]);
  const running = t.State === "online";
  const configLabel = (nameData?.configs || {})[systemConfigID] || (systemConfigID ? '配置名称读取不到' : '—');
  const reductionID = next?.reduction_id || (!maintenanceTarget && ((t.IsSuper ? nameData?.latest : nameData?.current) || group?.SystemReductionID));
  const reductionLabel = (nameData?.reductions || {})[reductionID] || (reductionID ? '还原点名称读取不到' : '—');

  const locked = running || installing;

  return <Modal open onClose={onClose} size="xl" title={<TerminalModalTitle t={t} installing={installing} external={external}/>}
      footer={<>
        {/* 机器在跑的时候这些都做不了，直接禁用并说明什么时候能做。 */}
        {!external && (installing ? <span className="hint" style={{ marginRight: "auto" }}>正在安装镜像，安装结束或放弃后可设为超管或删除</span>
          : running && <span className="hint" style={{ marginRight: "auto" }}>{t.IsSuper ? "终端运行中，关机后可取消超管或保存还原点" : "终端运行中，关机后可设为超管"}</span>)}
        {external
          ? <span className="hint" style={{ marginRight: "auto" }}>外部 iSCSI 系统盘不经过 NexBoot 的镜像、超管与安装流程</span>
          : t.IsSuper
            ? <>
                <button className="btn" disabled={locked} onClick={() => onSuper(false)}>取消超管</button>
                <button className="btn primary" disabled={locked} onClick={onStopSuper}><Icons.Snapshot size={12}/> 关机后存还原点</button>
              </>
            : <button className="btn" disabled={locked} onClick={() => onSuper(true)}>设为超管</button>}
        <button className="btn danger" disabled={installing} onClick={onDelete}>删除</button>
      </>}>
        <div style={{ display: "flex", flexDirection: "column", gap: 14 }}>
          {installing && (
            <div className="card" style={{ padding: 10, display: "flex", alignItems: "center", gap: 10, flexWrap: "wrap", background: "var(--cyan-soft)", borderColor: "oklch(0.55 0.1 200 / 0.4)" }}>
              <span style={{ fontWeight: 600, minWidth: 0, overflowWrap: "anywhere" }}>{install ? `正在用于安装镜像「${install.name}」` : "正在用于 ISO 安装"}</span>
              {install && <InstallationPhase session={install}/>}
              {install?.message && <span className="meta" style={{ minWidth: 0, overflowWrap: "anywhere" }}>{install.message}</span>}
              <button className="btn" style={{ marginLeft: "auto" }} onClick={() => setInstallOpen(true)}>查看安装</button>
            </div>
          )}
          <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(240px, 1fr))", gap: 14 }}>
            <DetailSection title="基础信息" icon={<Icons.Monitor size={12}/>}>
              <DetailKV k="终端名称" v={terminalTitle(t)}/>
              <DetailKV k="MAC 地址" v={fmtMac(t.MAC)}/>
              <DetailKV k="IP 地址" v={t.IP || "—"}/>
              <DetailKV k="状态" v={st.t}/>
              <DetailKV k="最后心跳" v={external ? "不可观测" : fmtTime(t.LastHeartbeatAt)}/>
            </DetailSection>
            <DetailSection title="分组网络" icon={<Icons.Network size={12}/>}>
              <DetailKV k="所属分组" v={group?.Name || "—"}/>
              <DetailKV k="IP 范围" v={group ? `${group.StartIP} → ${ipRangeEnd(group.StartIP, group.ClientMax)}` : "—"}/>
              <DetailKV k="网关" v={group?.Gateway || "—"}/>
              <DetailKV k="子网掩码" v={group?.Netmask || "—"}/>
              <DetailKV k="DNS" v={group ? [group.DNS1, group.DNS2].filter(Boolean).join(" / ") || "—" : "—"}/>
            </DetailSection>
          </div>
          {external ? (
            <ExternalDiskSection t={t} disk={externalDisk} loading={externalDiskLoading} error={externalDiskError} onChanged={reloadExternalDisk}/>
          ) : (
            <DetailSection title="系统盘" icon={<Icons.Layers size={12}/>}>
              {installing && <div className="hint" style={{ marginBottom: 4 }}>安装期间开机不使用分组的系统盘；下面是安装结束后恢复使用的系统盘。</div>}
              <DetailKV k={maintenanceTarget ? '适配目标镜像' : '系统镜像'} v={images.find(i => i.ID === systemImageID)?.Name || (maintenanceTarget ? '目标名称读取不到' : imageName || '—')}/>
              <DetailKV k="启动配置" v={configLabel}/>
              <DetailKV k="默认还原点" v={reductionLabel}/>
              <TerminalModelInfo t={t} modelRes={modelRes} identityRes={identityRes} hasWindowsPoint={hasWindowsPoint} maintenanceTarget={maintenanceTarget}/>
            </DetailSection>
          )}
          {!external && (
            <DetailSection title="数据盘" icon={<Icons.Disk size={12}/>}>
              {t.IsSuper && <div className="hint" style={{ marginBottom: 8 }}>数据盘可在线发布，无需关机。发布期间该磁盘短暂脱机，客户机下次开机生效。</div>}
              <div style={{ background: "var(--bg-0)", border: "1px solid var(--line-soft)", borderRadius: 6, overflow: "hidden" }}>
                <table className="t" style={{ margin: 0 }}>
                  <thead><tr><th>挂载目标</th>{t.IsSuper ? <><th>用途</th><th>当前发布点</th><th>未发布改动</th><th/></> : <><th>镜像</th><th>配置</th></>}</tr></thead>
                  <tbody>
                    {t.IsSuper ? superDisks.map(d => {
                      // 不能发布时说清是哪种情况，而不是只给个灰按钮。
                      const why = !d.ready ? "开机后可发布" : (d.written > 0 ? null : "无改动");
                      return (
                        <tr key={d.disk_id}>
                          <td className="mono" style={{ fontWeight: 600 }}>{d.mount_target}</td>
                          <td>{d.config_name || "—"}</td>
                          <td className="muted">{d.current_name || "—"}</td>
                          <td className={why ? "muted" : "mono"}>{why || fmtCap(d.written)}</td>
                          <td style={{ textAlign: "right" }}>
                            <button className="btn" style={{ padding: "3px 8px" }} disabled={!!why} onClick={() => onPublish(d)}>保存并发布</button>
                          </td>
                        </tr>
                      );
                    }) : disks.map(d => (
                      <tr key={d.ID}>
                        <td className="mono" style={{ fontWeight: 600 }}>{d.MountTarget}</td>
                        <td className="muted">{imageNameById(d.ImageID)}</td>
                        <td className="mono muted" style={{ fontSize: 12 }}>{d.ConfigID}</td>
                      </tr>
                    ))}
                    {!(t.IsSuper ? superDisks : disks).length && <tr><td colSpan={5} style={{ textAlign: "center", padding: 14, color: "var(--fg-faint)", fontSize: 12 }}>{disksLoading ? "加载中…" : "暂无数据盘"}</td></tr>}
                  </tbody>
                </table>
              </div>
            </DetailSection>
          )}
        </div>
        {installOpen && <InstallationDetails id={installID} onClose={() => setInstallOpen(false)} onChanged={onInstallChanged}/>}
    </Modal>;
}

// ExternalDiskSection 展示并维护一台外部分组客户机到 TrueNAS 的绑定。
// 写入只改 NexBoot 的登记；外部存储上的系统盘和 ACL 由管理员自行管理。
function ExternalDiskSection({ t, disk, loading, error, onChanged }) {
  const store = useStore();
  const conf = useConfirm();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [form, setForm] = useState({ portal: "", target_iqn: "", lun: 0, confirmed: false });
  const configured = !!disk?.Configured;

  const openBind = () => {
    setForm({ portal: disk?.Portal || "", target_iqn: disk?.TargetIQN || "", lun: disk?.LUN ?? 0, confirmed: false });
    setOpen(true);
  };
  const save = async () => {
    const portal = form.portal?.trim();
    const targetIQN = form.target_iqn?.trim();
    const lun = Number(form.lun);
    if (!portal || !targetIQN) { store.toast("请填写 Portal 与 Target IQN", "err"); return; }
    if (!Number.isInteger(lun) || lun < 0 || lun > 255) { store.toast("LUN 必须是 0 到 255 的整数", "err"); return; }
    if (!form.confirmed) { store.toast("请先确认该客户机已关机", "err"); return; }
    setBusy(true);
    try {
      await api.saveTerminalExternalDisk(t.ID, {
        portal, target_iqn: targetIQN, lun,
        expected_initiator_iqn: disk?.InitiatorIQN || "",
        confirm_offline: form.confirmed,
      });
      store.toast("外置系统盘绑定已保存");
      setOpen(false);
      onChanged();
    } catch (e) {
      store.toast(e.message || "保存失败", "err");
    } finally {
      setBusy(false);
    }
  };
  const clear = async () => {
    const ok = await conf.ask({ title: "清除外置系统盘绑定", danger: true,
      message: `请先确认客户机「${terminalTitle(t)}」已关机。只删除 NexBoot 中的绑定登记，TrueNAS 上的系统盘不会被删除或改动。` });
    if (!ok) return;
    setBusy(true);
    try {
      await api.deleteTerminalExternalDisk(t.ID, true);
      store.toast("外置系统盘绑定已清除");
      onChanged();
    } catch (e) {
      store.toast(e.message || "清除失败", "err");
    } finally {
      setBusy(false);
    }
  };
  // 外部系统盘没有本地 Windows 成功回报，开机失败告警只能由管理员确认后手动清除。
  // 先取当前故障版本（记录时间），确认时带回；期间出现新故障则后端拒绝，不会误删。
  const clearBootFailure = async () => {
    setBusy(true);
    let failure = null;
    try {
      const result = await api.getTerminalBootFailure(t.ID);
      failure = result && result.failure;
    } catch (e) {
      store.toast(e.message || "读取开机失败记录失败", "err");
      setBusy(false);
      return;
    }
    if (!failure || !failure.At) {
      store.toast("当前没有待确认的开机失败记录");
      setBusy(false);
      return;
    }
    const eventId = failure.EventID;
    if (!eventId) { store.toast("开机失败记录缺少事件版本，请刷新后重试", "err"); setBusy(false); return; }
    const ok = await conf.ask({ title: "清除开机失败告警", confirmText: "确认已恢复",
      message: `待确认故障：${BOOT_STAGE_LABEL[failure.Stage] || failure.Stage || "未知"}${failure.Code ? `，错误码 ${failure.Code}` : ""}，记录时间 ${failure.At}。\n仅在确认「${terminalTitle(t)}」已能从外置系统盘正常进入 Windows 后使用。这里只清除 NexBoot 的告警记录，不会修改 TrueNAS 或系统盘。` });
    if (!ok) { setBusy(false); return; }
    try {
      await api.clearTerminalBootFailure(t.ID, eventId);
      store.toast("开机失败告警已清除");
      onChanged();
    } catch (e) {
      store.toast(e.message || "清除失败，故障记录可能已更新，请重试", "err");
    } finally {
      setBusy(false);
    }
  };
  const copyInitiator = async () => {
    try {
      await navigator.clipboard.writeText(disk?.InitiatorIQN || "");
      store.toast("Initiator IQN 已复制");
    } catch {
      store.toast("复制失败，请手动选择复制", "err");
    }
  };

  return (
    <>
      <DetailSection title="外置系统盘" icon={<Icons.Disk size={12}/>}>
        <div className="hint" style={{ marginBottom: 8 }}>
          系统盘位于 TrueNAS 等外部 iSCSI 存储，NexBoot 只保存连接坐标并生成 iPXE；不导出本地镜像，也不探测外部会话。
          客户机需使用 UEFI 网络启动。
        </div>
        {error ? (
          <div role="alert" className="row" style={{ flexWrap: "wrap", justifyContent: "flex-end", marginBottom: 8 }}>
            {error} <button className="btn" onClick={onChanged}>重试</button>
          </div>
        ) : (
          <>
            <DetailKV k="绑定状态" v={loading ? "读取中…" : configured ? <span className="chip emerald">已绑定</span> : <span className="chip amber">未绑定</span>}/>
            <DetailKV k="Portal" v={loading ? "—" : disk?.Portal || "—"}/>
            <DetailKV k="Target IQN" v={loading ? "—" : disk?.TargetIQN || "—"}/>
            <DetailKV k="LUN" v={loading ? "—" : String(disk?.LUN ?? "—")}/>
            <DetailKV k="Initiator IQN" v={<span style={{ display: "inline-flex", alignItems: "center", gap: 8, flexWrap: "wrap", justifyContent: "flex-end" }}>
              <span>{loading ? "—" : disk?.InitiatorIQN || "—"}</span>
              {!loading && disk?.InitiatorIQN && <button className="btn" style={{ padding: "2px 8px" }} onClick={copyInitiator}>复制</button>}
            </span>}/>
          </>
        )}
        <div className="row" style={{ gap: 8, marginTop: 10, justifyContent: "flex-end" }}>
          <button className="btn" disabled={loading || !!error || busy} onClick={openBind}>{configured ? "修改绑定" : "配置绑定"}</button>
          {configured && <button className="btn danger" disabled={busy} onClick={clear}>清除绑定</button>}
          <button className="btn" disabled={busy} onClick={clearBootFailure} title="确认客户机已能正常进入 Windows 后清除开机失败告警">确认已恢复</button>
        </div>
        <div className="hint" style={{ marginTop: 8 }}>
          在 TrueNAS 侧按上面的 Initiator IQN 配置访问控制。同一 Portal、Target IQN 与 LUN 只能绑定一台客户机；
          不同地址或别名指向同一块盘的情况无法自动识别，需由管理员保证。
        </div>
      </DetailSection>

      <Modal open={open} onClose={() => !busy && setOpen(false)} size="md" title={`外置系统盘 · ${terminalTitle(t)}`}
        footer={<><button className="btn" disabled={busy} onClick={() => setOpen(false)}>取消</button><button className="btn primary" disabled={busy} onClick={save}>{busy ? "保存中…" : "保存绑定"}</button></>}>
        <div className="hint" style={{ marginBottom: 10 }}>
          修改前请确认该客户机已关机。开机中的客户机改绑定会指向另一块系统盘，可能造成数据损坏。
        </div>
        <Field label="Portal" required hint="IPv4 地址或主机名，可带端口；端口默认 3260"><input className="input mono" aria-label="Portal" style={{ width: "100%" }} value={form.portal || ""} onChange={e => setForm({ ...form, portal: e.target.value })} placeholder="10.0.0.5 或 truenas.local:3260"/></Field>
        <Field label="Target IQN" required hint="形如 iqn.2026-01.com.example:windows01"><input className="input mono" aria-label="Target IQN" style={{ width: "100%" }} value={form.target_iqn || ""} onChange={e => setForm({ ...form, target_iqn: e.target.value })} placeholder="iqn.2026-01.com.example:windows01"/></Field>
        <Field label="LUN" required hint="0 到 255"><input className="input mono" aria-label="LUN" type="number" min="0" max="255" style={{ width: "100%" }} value={form.lun} onChange={e => setForm({ ...form, lun: e.target.value })}/></Field>
        <label className="row" style={{ gap: 8, marginTop: 10, fontSize: 13, cursor: "pointer" }}>
          <input type="checkbox" checked={!!form.confirmed} onChange={e => setForm({ ...form, confirmed: e.target.checked })} aria-label="请确认该客户机已关机"/>
          请确认该客户机已关机
        </label>
      </Modal>
      {conf.node}
    </>
  );
}

// 外部系统盘开机失败阶段的界面名称；弹窗展示当前要确认的那条故障。
const BOOT_STAGE_LABEL = {
  sanhook: "连接外部系统盘失败",
  sanboot: "从外部系统盘引导失败",
  boot_mode: "启动方式不符（需要 UEFI）",
  windows: "未收到 Windows 启动成功回报",
};

// 与安装服务按阶段下发的开机脚本一一对应。
const INSTALL_NEXT_BOOT = {
  preparing: '服务器正在准备安装资源，准备好后再开机。',
  waiting: '进入 ISO 安装程序，系统装到服务器新建的安装盘。',
  installing: '安装进行中，请勿重启；中途重启不会回到安装程序，需在安装详情里处理。',
  initializing: '从新装好的系统盘启动，完成首次初始化。',
  installed: '等待安装保存完成，此时开机不会启动任何系统。',
  saving: '等待安装保存完成，此时开机不会启动任何系统。',
  verifying: '启动新镜像做开机验证，验证成功后发布镜像。',
  cancelling: '正在清理安装资源，此时开机不会启动任何系统。',
  failed: '安装失败，开机不会启动任何系统；请在安装详情里重试或放弃。',
};

function nextBootText(next) {
  if (next?.kind === 'install') return INSTALL_NEXT_BOOT[next.reason] || '正在 ISO 安装，开机按安装进度处理。';
  if (next?.kind === 'wait') return next.reason === 'finalizing'
    ? '等待服务器保存适配结果；任务成功后再开机验证 Windows。'
    : '服务器正在准备维护任务，请等待准备完成后再开机。';
  if (next?.kind === 'winpe') {
    if (next.state === 'booted') return '已进入维护环境，请等待处理完成并自动关机；任务成功后再开机验证 Windows。';
    if (next.reason === 'automatic_identity') return '首次开机会进入维护环境完成启动准备；自动关机且任务成功后，再开机验证 Windows。';
    if (next.mode === 'probe' || next.reason === 'pending_probe') return '开机进入维护环境进行启动网卡检测，完成后自动关机。';
    return next.mode === 'adapt' || next.reason === 'pending_adapt'
      ? '开机进入维护环境做完整适配，完成后自动关机；任务成功后再开机验证 Windows。'
      : '开机进入维护环境完成客户机启动准备，完成后自动关机；任务成功后再开机验证 Windows。';
  }
  if (next?.kind === 'system') {
    if (next.reason === 'unverified') return '尝试启动 Windows。';
    if (next.reason === 'linux') return '直接启动 Linux。';
    if (next.reason === 'automatic_template') return '自动生成网卡配置后启动 Windows。';
    if (next.reason === 'super') return '启动超管环境，使用最新可用还原点。';
    return '直接启动 Windows。';
  }
  if (next?.reason === 'unconfigured') return '尚未配置启动系统，请检查分组的系统镜像与配置。';
  if (next?.reason === 'unverified') return '尚未确认该机型在当前还原点上的开机情况，请查看机型记录。';
  return '下一次启动行为尚未确认，请刷新启动信息。';
}

function TerminalModelInfo({ t, modelRes, identityRes, hasWindowsPoint, maintenanceTarget }) {
  const store = useStore();
  const model = modelRes.data;
  const next = identityRes.data?.next_boot;
  const maintenance = ['wait', 'winpe'].includes(next?.kind) || !!next?.task_id || model?.status === 'adapting';
  const samePoint = hasWindowsPoint && (!maintenanceTarget || (next?.config_id && next?.reduction_id))
    && !(next?.config_id && model?.config_id && next.config_id !== model.config_id)
    && !(next?.reduction_id && model?.reduction_id && next.reduction_id !== model.reduction_id);
  // 只说本机在当前点上的开机结果；适配记录、沿用记录都不代表本机开过机。
  const evidence = model?.boot_verified_at ? '本机已开机成功'
    : model?.failure ? ({ windows: '上次未收到 Windows 成功回报', template: '网卡模板两次没进系统', sanhook: '上次连接系统盘失败', sanboot: '上次引导系统盘失败', boot_mode: '启动模式与镜像不匹配' }[model.failure.stage] || '上次启动失败')
    : '本机在当前还原点上还没有开机成功的回报';
  return <>
    <DetailKV k="机型" v={modelRes.error ? <span role="alert" className="row" style={{ flexWrap: 'wrap', justifyContent: 'flex-end' }}>{modelRes.error} <button className="btn" onClick={modelRes.reload}>重试机型</button></span> : model?.profile_id ? <span className="row" style={{ flexWrap: 'wrap', justifyContent: 'flex-end', fontFamily: 'var(--font-ui)' }}><span>{model.profile_name}</span>{samePoint && <span className="meta" title={model.failure ? `${model.failure.code || ''} ${fmtTime(model.failure.at)}` : undefined}>{evidence}</span>}{hasWindowsPoint && model.status === 'failed' && <button className="btn primary" disabled={maintenance || identityRes.loading || !!identityRes.error} title={maintenance ? '已有维护任务，请等待任务结束' : undefined} onClick={() => store.goto('models', { filterProfileId: model.profile_id, filterProfileName: model.profile_name, sourceConfigId: model.config_id, sourceTerminalId: t.ID })}>完整适配</button>}</span> : modelRes.loading ? '读取中…' : '首次开机后自动识别'}/>
    <DetailKV k="预计下次启动" v={identityRes.error ? <span role="alert" className="row" style={{ flexWrap: 'wrap', justifyContent: 'flex-end' }}>读取失败：{identityRes.error} <button className="btn" onClick={identityRes.reload}>重试启动信息</button></span> : <span className="row" style={{ fontFamily: 'var(--font-ui)', flexWrap: 'wrap', justifyContent: 'flex-end' }}><span>{identityRes.loading ? '读取中…' : nextBootText(next)}</span>{next?.task_id && <button className="btn ghost" onClick={() => store.goto('tasks', { taskId: next.task_id })}>查看任务</button>}</span>}/>
  </>;
}

function DetailSection({ title, icon, children }) {
  return (
    <div style={{ background: "var(--bg-0)", border: "1px solid var(--line-soft)", borderRadius: 8, padding: 12 }}>
      <div className="card-title-zh" style={{ display: "flex", alignItems: "center", gap: 8, marginBottom: 8 }}>{icon}{title}</div>
      {children}
    </div>
  );
}

function DetailKV({ k, v }) {
  return (
    <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: 8, minWidth: 0, padding: "7px 0", borderBottom: "1px solid var(--line-soft)", fontSize: 13 }}>
      <span style={{ color: "var(--fg-faint)", flexShrink: 0 }}>{k}</span>
      <span className="mono" style={{ fontWeight: 500, minWidth: 0, overflowWrap: "anywhere" }}>{v}</span>
    </div>
  );
}


window.PageTerminals = PageTerminals;

export { PageTerminals };
