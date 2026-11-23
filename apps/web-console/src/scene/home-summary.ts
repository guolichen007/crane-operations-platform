// API-mode homepage numbers (H2-1D-2): every value is one field of the authoritative operations
// summary (GET /api/v1/operations/summary). Nothing here is computed from the map's Inventory/Shadow
// view-models, and no two possibly-overlapping server counts are added together.
// Demo mode keeps scene/home-metrics.ts (local fixtures, always tagged DEMO).
import type { OperationsSummary } from '../../../../contracts/typescript/types.gen';
import type { AlarmWindow } from '../cloud/api';
import type { HomeKpi } from './home-metrics';

export const WINDOW_LABEL: Record<AlarmWindow, string> = { PT1H: '近 1 小时', PT6H: '近 6 小时', PT24H: '近 24 小时', P7D: '近 7 天' };

/**
 * Card → server field (H2-1D task table):
 *   registered     metrics.assets.registered        click → Inventory list, same authorization + region (exact)
 *   real-connected metrics.real.connected           click → Inventory list, marked "not the exact KPI set"
 *   alarm-real     metrics.alarm.devices.REAL       click → Inventory list, marked "not the exact KPI set"
 *   pending-review metrics.real.pendingReview       click → server-provided review asset ids (≤100 of N)
 *   no-runtime     metrics.assets.noRuntime         click → Inventory list, marked "not the exact KPI set"
 */
export function summaryKpis(s: OperationsSummary | null): HomeKpi[] {
  const m = s?.metrics;
  const v = (n: number | undefined) => (m ? (n as number) : null);
  const window = s ? WINDOW_LABEL[s.freshness.alarmWindow] : '';
  return [
    {
      id: 'registered',
      label: '登记设备',
      value: v(m?.assets.registered),
      unit: '台',
      detail: m ? `${m.projects} 个项目 · 草稿 ${m.assets.draft} · 停用 ${m.assets.outOfService}` : '—',
      filter: 'all',
      tone: 'neutral',
      tag: '登记',
      hint: '服务端统计：授权范围内未退役的登记资产。点击打开同授权、同行政区的登记资产清单',
    },
    {
      id: 'real-connected',
      label: '真实在线',
      value: v(m?.real.connected),
      unit: '台',
      detail: m ? `真实绑定 ${m.bound.REAL} · 模拟绑定 ${m.bound.SIMULATION}（模拟不计入）` : '—',
      filter: 'all',
      tone: 'ok',
      hint: '服务端统计：在用资产上至少一个真实运行身份连接且观测时间在新鲜度内。模拟 / 测试在线不计入；不代表正在作业',
    },
    {
      id: 'alarm-real',
      label: '当前真实告警',
      value: v(m?.alarm.devices.REAL),
      unit: '台',
      detail: m ? `${window}告警记录 ${m.alarm.records.total} 条（全部来源）` : '—',
      filter: 'all',
      tone: 'critical',
      hint: '卡片数字：真实在线且当前告警的在用资产数。下方为时间窗内的告警记录总数（服务端计数，不是最近 100 条明细的长度，也不是未处理数）',
    },
    {
      id: 'pending-review',
      label: '待复核设备',
      value: v(m?.real.pendingReview),
      unit: '台',
      detail: m ? `草稿 / 停用资产上的真实在线 · 其中告警 ${m.real.pendingReviewAlarm}` : '—',
      filter: 'PENDING_REVIEW',
      tone: 'warning',
      hint: '服务端统计：草稿或停用资产上出现新鲜的真实连接，需要确认资产状态。点击列出服务端返回的资产（最多 100 条）',
    },
    {
      id: 'no-runtime',
      label: '无运行身份',
      value: v(m?.assets.noRuntime),
      unit: '台',
      detail: '未绑定任何真实 / 模拟 / 测试运行身份',
      filter: 'all',
      tone: 'muted',
      hint: '服务端统计：登记资产中没有任何运行身份绑定的数量',
    },
  ];
}

export type AttentionRow = { id: string; label: string; value: number | null; filter?: string; color: string; hint: string };
/**
 * "需要关注" rows. Each is ONE independent server field; REAL offline / stale / unknown time can overlap
 * on one asset (several REAL identities), so they are listed separately and never summed.
 */
export function summaryAttention(s: OperationsSummary | null): AttentionRow[] {
  const r = s?.metrics.real;
  const n = (x: number | undefined) => (s ? (x as number) : null);
  return [
    { id: 'pending-review-alarm', label: '待复核且告警', value: n(r?.pendingReviewAlarm), filter: 'PENDING_REVIEW', color: 'var(--critical)', hint: '草稿 / 停用资产上的真实在线并告警' },
    { id: 'real-offline', label: '真实离线', value: n(r?.offline), color: '#7b8ea3', hint: '有真实运行身份报告离线的资产数' },
    { id: 'real-stale', label: '真实数据过期', value: n(r?.stale), color: 'var(--warning)', hint: '真实运行身份报告连接但最后观测时间超出新鲜度阈值' },
    { id: 'real-unknown-time', label: '真实时间未知', value: n(r?.unknownTime), color: '#8a7fa8', hint: '真实运行身份报告连接但没有可用的观测时间' },
    { id: 'unlocated', label: '无空间位置', value: n(s?.metrics.assets.unlocated), color: '#5c7791', hint: '所属项目没有可识别的行政区代码；只在全国范围计入' },
  ];
}

/** Region partition shown next to the region navigation: Σ children + scope level + unlocated = registered. */
export function regionPartition(s: OperationsSummary) {
  const children = s.regions.reduce((n, r) => n + r.registered, 0);
  return { children, atScopeLevel: s.metrics.assets.atScopeLevel, unlocated: s.metrics.assets.unlocated, registered: s.metrics.assets.registered };
}

export type MaintenanceKpi = { openWorkOrders: number; maintenanceDue: number; inspectionDue: number } | null;
/**
 * R13 atlas homepage: six cards in the reference-design order. Each card is one authoritative field or
 * an explicit "未接入" — never a placeholder number:
 *   在管行车   metrics.assets.registered                 (summary)
 *   在线      metrics.real.connected                    (summary; SIM / TEST never counted)
 *   运行异常   metrics.alarm.devices.REAL                (summary)
 *   今日自动作业量 / 自动作业时长  metrics.operation = NOT_AVAILABLE → 「未接入」
 *   维护待办   maintenance center attention.openWorkOrders (REAL only; GET /maintenance/center)
 */
export function atlasKpis(s: OperationsSummary | null, maintenance: MaintenanceKpi, maintenanceError: boolean): HomeKpi[] {
  const m = s?.metrics;
  const v = (n: number | undefined) => (m ? (n as number) : null);
  const window = s ? WINDOW_LABEL[s.freshness.alarmWindow] : '';
  const opNa = !m || m.operation.status === 'NOT_AVAILABLE';
  return [
    { id: 'registered', label: '在管行车', value: v(m?.assets.registered), unit: '台', detail: m ? `${m.projects} 个项目 · 待复核 ${m.real.pendingReview}` : '—', filter: 'all', tone: 'neutral', hint: '服务端统计：授权范围内未退役的登记资产。点击打开同范围的登记设备清单' },
    { id: 'real-connected', label: '在线', value: v(m?.real.connected), unit: '台', detail: m ? `真实在线 · 模拟绑定 ${m.bound.SIMULATION} 不计入` : '—', filter: 'all', tone: 'ok', hint: '服务端统计：至少一个真实运行身份连接且观测时间在新鲜度内；模拟 / 测试不计入，不代表正在作业' },
    { id: 'alarm-real', label: '运行异常', value: v(m?.alarm.devices.REAL), unit: '台', detail: m ? `${window}告警记录 ${m.alarm.records.total} 条` : '—', filter: 'ALARM', tone: 'critical', hint: '卡片数字：真实在线且当前告警的资产数（服务端）。点击在地图上仅看告警设备' },
    { id: 'today-ops', label: '今日自动作业量', value: null, unit: '次', detail: '作业统计接口尚未接入', filter: 'all', tone: 'muted', na: opNa ? '未接入' : undefined, hint: '服务端 operation 指标为 NOT_AVAILABLE：没有按天的作业量契约，不显示数字' },
    { id: 'auto-hours', label: '自动作业时长', value: null, unit: '小时', detail: '作业统计接口尚未接入', filter: 'all', tone: 'muted', na: opNa ? '未接入' : undefined, hint: '服务端 operation 指标为 NOT_AVAILABLE：没有自动作业时长契约，不显示数字' },
    {
      id: 'maintenance',
      label: '维护待办',
      value: maintenance ? maintenance.openWorkOrders : null,
      unit: '项',
      detail: maintenance ? `维护到期 ${maintenance.maintenanceDue} · 检验到期 ${maintenance.inspectionDue}` : maintenanceError ? '维护数据暂不可用' : '—',
      filter: 'all',
      tone: 'warning',
      to: '/maintenance',
      na: !maintenance && maintenanceError ? '不可用' : undefined,
      hint: '维护与到期中心：未完成的真实维护工单（不含模拟）。点击进入维护与到期',
    },
  ];
}
