<script setup lang="ts">
// 异常摘要（右下，可折叠）。条目 = 当前授权范围内状态为「告警」的设备（地图同源：Inventory + Shadow），
// 最多 4 条；点击选中设备。条数与时间窗告警记录总数来自服务端运营统计；没有统计时显示「—」，不写 0。
// 不展示持续时长：现有接口没有告警开始时间与处理状态契约，不能编造。
import { computed } from 'vue';
import { storeToRefs } from 'pinia';
import { AlertTriangle, ChevronDown, ChevronUp } from 'lucide-vue-next';
import { useOperations } from '../../../stores/operations';
import { formatCloudTime } from '../../../cloud/format';
import { WINDOW_LABEL } from '../../../scene/home-summary';
import type { OperationsSummary } from '../../../../../../contracts/typescript/types.gen';
import type { HomeDataState } from '../../../scene/home-metrics';

const props = defineProps<{ demo: boolean; summary: OperationsSummary | null; state: HomeDataState; collapsed: boolean }>();
const emit = defineEmits<{ toggle: [] }>();
const store = useOperations();
const { scopedDevices, selectedId } = storeToRefs(store);
const alarms = computed(() =>
  scopedDevices.value
    .filter((d) => d.status === 'ALARM')
    .sort((a, b) => (b.heartbeat || '').localeCompare(a.heartbeat || ''))
);
const total = computed(() => (props.demo ? alarms.value.length : props.summary ? props.summary.metrics.alarm.devicesAll : null));
const records = computed(() =>
  props.summary ? `${WINDOW_LABEL[props.summary.freshness.alarmWindow]}告警记录 ${props.summary.metrics.alarm.records.total} 条` : props.demo ? '演示告警（非现场）' : '告警记录总数不可用'
);
const src = (s: string | null) => (s === 'REAL' ? 'REAL' : s === 'SIMULATION' ? 'SIM' : s === 'TEST' ? 'TEST' : '—');
</script>
<template>
  <section class="atlas-ui atlas-alarms" :class="{ collapsed }" data-testid="atlas-alarms" aria-label="异常摘要">
    <button type="button" class="atlas-alarms-head" :aria-expanded="!collapsed" @click="emit('toggle')">
      <AlertTriangle :size="15" /><strong>异常摘要</strong>
      <span class="count" data-testid="atlas-alarm-total">{{ state === 'unavailable' && !demo ? '不可用' : total === null ? '—' : `当前告警 ${total} 台` }}</span>
      <ChevronDown v-if="!collapsed" :size="14" /><ChevronUp v-else :size="14" />
    </button>
    <template v-if="!collapsed">
      <button
        v-for="d in alarms.slice(0, 4)"
        :key="d.deviceId"
        type="button"
        class="atlas-alarm-row"
        :class="{ active: selectedId === d.deviceId }"
        :data-device-id="d.deviceId"
        @click="store.select(d.deviceId)"
      >
        <i>!</i>
        <span><b>{{ d.projectName }}</b><small>{{ d.deviceName || d.deviceId }} · {{ src(d.runtimeSource) }}</small></span>
        <time>{{ d.heartbeat ? formatCloudTime(d.heartbeat).slice(5, 16) : '—' }}</time>
      </button>
      <p v-if="!alarms.length" class="muted" data-testid="atlas-alarm-empty">{{ state === 'loading' ? '正在读取…' : '当前范围没有告警设备。' }}</p>
      <footer>
        <span>{{ records }}</span>
        <RouterLink v-if="!demo" to="/alarms" data-testid="atlas-alarm-more">查看全部 ›</RouterLink>
      </footer>
    </template>
  </section>
</template>
