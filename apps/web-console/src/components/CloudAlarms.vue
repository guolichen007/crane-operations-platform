<script setup lang="ts">
import { computed, ref } from 'vue';
import { useMutation, useQuery, useQueryClient } from '@tanstack/vue-query';
import { listAlarms } from '../cloud/api';
import { ApiError } from '../cloud/client';
import { listAlarmInstances, ackAlarmInstance, type AlarmInstanceView } from '../cloud/maintenance';
import { formatCloudTime } from '../cloud/format';
import { useCloudQuery } from '../cloud/useCloudQuery';
import SeverityBadge from './SeverityBadge.vue';
import StatusPill from './StatusPill.vue';
const queryClient = useQueryClient();
const { data, error, loading, refresh } = useCloudQuery(listAlarms);
const instState = ref('');
const instSeverity = ref('');
const instCursor = ref<string | undefined>(undefined);
const instNotice = ref('');
const instError = ref('');
const instances = useQuery({
  queryKey: computed(() => ['rf01-alarm-instances', instState.value, instSeverity.value, instCursor.value ?? '']),
  queryFn: () => listAlarmInstances({ state: instState.value || undefined, severity: instSeverity.value || undefined, cursor: instCursor.value, limit: 50 }),
});
const ackMut = useMutation({
  mutationFn: (inst: AlarmInstanceView) => ackAlarmInstance(inst.id, inst.rowVersion, '操作员已查看知悉'),
  onSuccess: () => {
    instNotice.value = '已记录人工知悉确认（不清除现场故障，不写入 PLC）';
    instError.value = '';
    void queryClient.invalidateQueries({ queryKey: ['rf01-alarm-instances'] });
  },
  onError: (e: unknown) => {
    instNotice.value = '';
    if (e instanceof ApiError) {
      if (e.status === 409) {
        instError.value = '版本冲突：该告警实例已被他人更新，已自动刷新列表，请核对后重试。';
        void queryClient.invalidateQueries({ queryKey: ['rf01-alarm-instances'] });
        return;
      }
      if (e.status === 403) {
        instError.value = '没有知悉确认权限（仅维护人员或管理员可操作）。';
        return;
      }
      if (e.status === 404) {
        instError.value = '告警实例不存在或不在当前授权项目范围内。';
        return;
      }
    }
    instError.value = e instanceof Error ? e.message : '知悉确认失败';
  },
});
const search = ref('');
const device = ref(''),
  date = ref('');
const deviceIds = computed(() => [...new Set((data.value ?? []).map((a) => a.deviceId))]);
const filtered = computed(() =>
  (data.value ?? []).filter(
    (a) =>
      (!device.value || a.deviceId === device.value) &&
      (!date.value || formatCloudTime(a.sentAt).startsWith(date.value)) &&
      `${a.deviceId} ${a.payload.code} ${a.payload.text}`
        .toLowerCase()
        .includes(search.value.toLowerCase())
  )
);
</script>
<template>
  <section data-testid="cloud-alarms">
    <div class="alarm-summary-strip">
      <div>
        <span>最近上报记录</span><b>{{ data?.length ?? '—' }}</b>
      </div>
      <div>
        <span>关联设备</span><b>{{ deviceIds.length }}</b>
      </div>
      <div><span>处理状态</span><strong>暂不支持</strong></div>
      <div><span>告警分级</span><strong>设备协议未提供</strong></div>
    </div>
    <p class="cloud-alarm-note">
      数据来源：云端告警记录 · 最近最多 100 条已上报告警；平台暂不提供告警处理状态与云端确认。时间：北京时间。
    </p>
    <div class="filter-toolbar">
      <label class="search-box"
        ><input
          v-model="search"
          aria-label="搜索云端告警"
          placeholder="设备、告警码或描述" /></label
      ><button @click="refresh">刷新告警</button>
      <select v-model="device" aria-label="告警设备筛选">
        <option value="">全部设备</option>
        <option v-for="id in deviceIds" :key="id">{{ id }}</option>
      </select>
      <input v-model="date" type="date" aria-label="告警日期" />
    </div>
    <p v-if="error" role="status">{{ error }}{{ data ? '；以下保留上次读取的记录' : '' }}</p>
    <p v-else-if="loading" role="status">正在读取告警记录…</p>
    <div class="table-wrap">
      <table>
        <thead>
          <tr>
            <th>设备编号</th>
            <th>告警码</th>
            <th>等级</th>
            <th>描述</th>
            <th>上报时间（北京时间）</th>
            <th>来源</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="alarm in filtered" :key="alarm.messageId" data-testid="cloud-alarm">
            <td>
              <router-link :to="`/devices/${encodeURIComponent(alarm.deviceId)}`">{{
                alarm.deviceId
              }}</router-link>
            </td>
            <td>{{ alarm.payload.code }}</td>
            <td><SeverityBadge severity="未分级" /></td>
            <td>{{ alarm.payload.text }}</td>
            <td>
              <time :title="alarm.sentAt" :datetime="alarm.sentAt">{{
                formatCloudTime(alarm.sentAt)
              }}</time>
            </td>
            <td><StatusPill label="云端上报" /></td>
          </tr>
        </tbody>
      </table>
    </div>
    <p v-if="!loading && !error && !filtered.length" class="empty-state">无匹配的云端告警记录</p>

    <section class="alarm-instances-block" data-testid="rf01-alarm-instances">
      <h3>REAL / V2 告警实例（服务端筛选与游标分页）</h3>
      <div class="filter-toolbar">
        <select v-model="instState" aria-label="实例状态" @change="instCursor = undefined">
          <option value="">全部状态</option>
          <option value="ACTIVE">活动中</option>
          <option value="CLEARED">已恢复</option>
        </select>
        <select v-model="instSeverity" aria-label="实例级别" @change="instCursor = undefined">
          <option value="">全部级别</option>
          <option value="CRITICAL">严重</option>
          <option value="WARNING">警告</option>
          <option value="INFO">提示</option>
        </select>
        <button @click="instances.refetch()">刷新实例</button>
        <button v-if="instCursor" @click="instCursor = undefined">回到首页</button>
        <button v-if="instances.data.value?.nextCursor" data-testid="rf01-alarm-next-page" @click="instCursor = instances.data.value?.nextCursor ?? undefined">下一页</button>
      </div>
      <p v-if="instNotice" role="status" data-testid="rf01-alarm-notice">{{ instNotice }}</p>
      <p v-if="instError" role="alert" data-testid="rf01-alarm-error">{{ instError }}</p>
      <div v-if="instances.data.value?.items.length" class="table-wrap">
        <table>
          <thead>
            <tr>
              <th>资产 / 运行身份</th>
              <th>告警码 / 条件</th>
              <th>级别</th>
              <th>故障状态</th>
              <th>知悉状态</th>
              <th>更新时间</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="inst in instances.data.value.items" :key="inst.id" :data-alarm-id="inst.id" data-testid="rf01-alarm-instance">
              <td>{{ inst.assetId }} / {{ inst.runtimeId }}</td>
              <td><b>{{ inst.code }}</b><div>{{ inst.text }}</div></td>
              <td>{{ inst.severity }}</td>
              <td>{{ inst.state === 'ACTIVE' ? '活动中' : inst.clearedTimeKnown ? '已恢复' : '已恢复（时间未知）' }}</td>
              <td>{{ inst.ackState === 'ACKED' ? `已知悉（${inst.ackedBy ?? ''}）` : '未知悉' }}</td>
              <td>{{ formatCloudTime(inst.updatedAt) }}</td>
              <td>
                <button v-if="inst.ackState === 'UNACKED'" :disabled="ackMut.isPending.value" data-testid="rf01-alarm-ack-btn" @click="ackMut.mutate(inst)">知悉确认</button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <p v-else-if="!instances.isLoading.value" class="empty-state">暂无 V2 告警实例</p>
    </section>
  </section>
</template>
<style scoped>
.cloud-alarm-note {
  color: #92a4af;
  margin-bottom: 18px;
  line-height: 1.7;
}
</style>
