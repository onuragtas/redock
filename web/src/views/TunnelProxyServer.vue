<script setup>
import BaseButton from "@/components/BaseButton.vue";
import BaseIcon from "@/components/BaseIcon.vue";
import CardBox from "@/components/CardBox.vue";
import CardBoxModal from "@/components/CardBoxModal.vue";
import FormControl from "@/components/FormControl.vue";
import FormField from "@/components/FormField.vue";
import SectionTitleLineWithButton from "@/components/SectionTitleLineWithButton.vue";
import { useLayoutToggle } from "@/composables/useLayoutToggle";
import { usePaginationFilter } from "@/composables/usePaginationFilter";

import ApiService from "@/services/ApiService";
import {
  mdiAccount,
  mdiCircle,
  mdiConnection,
  mdiContentCopy,
  mdiDelete,
  mdiEarth,
  mdiEthernet,
  mdiChevronLeft,
  mdiChevronRight,
  mdiMagnify,
  mdiRefresh,
  mdiServerNetwork,
  mdiPlus,
  mdiTunnel,
  mdiViewGridOutline,
  mdiViewList
} from "@mdi/js";
import { computed, onMounted, ref } from "vue";
import { useToast } from "vue-toastification";
import { useI18n } from "vue-i18n";

const proxies = ref([]);
const isDeleteModalActive = ref(false);
const loading = ref(false);
const configLoading = ref(false);
const selectedTunnel = ref(null);
const serverConfig = ref({
  cloudflare_zone_id: "",
  domain_suffix: "",
  enabled: false
});
const cloudflareZones = ref([]);
const configSaving = ref(false);
const toast = useToast();
const { t } = useI18n();

// Whether a tunnel's protocol enables a transport ("all" or a "+"-combo like "http+tcp").
function protoHas(tunnel, kind) {
  const p = (tunnel.protocol || "").toLowerCase();
  return p === "all" || p.includes(kind);
}

// Connection info from outside: address and short description per protocol
function getConnectionLines(tunnel) {
  const domain = tunnel.domain || "";
  const port = tunnel.port;
  const protocol = (tunnel.protocol || "http").toLowerCase();
  const isAll = protocol === "all";
  const hasHTTP = isAll || protocol.includes("http");
  const hasTCP = isAll || protocol.includes("tcp");
  const hasUDP = isAll || protocol.includes("udp");
  const lines = [];
  if (hasHTTP) {
    const scheme = protocol === "https" ? "https" : "http";
    lines.push({
      label: protocol === "https" ? t("tps.connHttpLabelHttps") : t("tps.connHttpLabelHttp"),
      value: `${scheme}://${domain}`,
      desc: t("tps.connHttpDesc")
    });
  }
  if (hasTCP) {
    lines.push({
      label: "TCP",
      value: `${domain}:${port}`,
      desc: t("tps.connTcpDesc")
    });
  }
  if (hasUDP) {
    lines.push({
      label: "UDP",
      value: `${domain}:${port}`,
      desc: t("tps.connUdpDesc")
    });
  }
  return lines;
}

function copyConnection(value) {
  navigator.clipboard.writeText(value).then(() => {
    toast.success(t("common.copied"));
  }).catch(() => {
    toast.error(t("common.copyFailed"));
  });
}

const tunnelStats = computed(() => {
  const total = proxies.value.length;
  const active = activeCount.value;
  return { total, active };
});

const {
  searchQuery,
  filteredItems,
  paginatedItems,
  currentPage,
  totalPages,
  paginationInfo,
  pages,
  nextPage,
  prevPage,
  goToPage
} = usePaginationFilter(proxies, undefined, 8);

const activeCount = ref(0);

const tunnelList = async () => {
  loading.value = true;
  try {
    const response = await ApiService.tunnelDomainsList();
    if (response?.data?.data) {
      proxies.value = (response.data.data || []).map((d) => ({
        id: d.id,
        domain: d.full_domain || d.subdomain,
        Domain: d.full_domain || d.subdomain,
        port: d.port,
        Port: d.port,
        protocol: d.protocol || "http",
        UpdatedAt: d.created_at,
        created_at: d.created_at,
        owner_email: d.owner_email,
        owner_label: d.owner_label || (d.user_id === 0 ? "admin" : (d.owner_email || "")),
        user_id: d.user_id,
        active: d.active,
        started: d.started,
        bound_user_id: d.bound_user_id,
        status: d.status,
        status_summary: d.status_summary,
        last_used_at: d.last_used_at
      }));
      activeCount.value = response?.data?.active_count ?? proxies.value.filter((p) => p.active).length;
    }
  } catch (error) {
    console.error("Failed to load tunnel domains:", error);
  } finally {
    loading.value = false;
  }
};

const deleteModal = (tunnel) => {
  selectedTunnel.value = tunnel;
  isDeleteModalActive.value = true;
};

const deleteSubmit = async () => {
  if (!selectedTunnel.value) return;
  try {
    await ApiService.tunnelDomainDelete(selectedTunnel.value.id);
    isDeleteModalActive.value = false;
    selectedTunnel.value = null;
    await tunnelList();
  } catch (error) {
    console.error("Failed to delete domain:", error);
  }
};

const formatDate = (dateString) => {
  return new Date(dateString).toLocaleDateString("en-US", {
    year: "numeric",
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit"
  });
};

const GRID_MIN_ITEMS = 2;
const {
  isGridLayout,
  layoutClass,
  toggleLayout
} = useLayoutToggle(paginatedItems, { minItemsForGrid: GRID_MIN_ITEMS });
const layoutToggleLabel = computed(() =>
  isGridLayout.value ? t("tps.listView") : t("tps.gridView")
);
const layoutToggleIcon = computed(() =>
  isGridLayout.value ? mdiViewList : mdiViewGridOutline
);

const loadConfig = async () => {
  try {
    const res = await ApiService.tunnelServerGetConfig();
    const d = res?.data?.data;
    if (d) {
      serverConfig.value = {
        cloudflare_zone_id: d.cloudflare_zone_id ?? "",
        domain_suffix: d.domain_suffix ?? "",
        enabled: !!d.enabled
      };
    }
  } catch (e) {
    console.error("Failed to load tunnel server config:", e);
  }
};

const saveConfigField = async (updates) => {
  if (configSaving.value) return;
  configSaving.value = true;
  try {
    await ApiService.tunnelServerUpdateConfig(updates);
    if (updates.enabled !== undefined) serverConfig.value.enabled = updates.enabled;
  } catch (e) {
    console.error("Failed to update tunnel server config:", e);
  } finally {
    configSaving.value = false;
  }
};

const loadZones = async () => {
  configLoading.value = true;
  try {
    const res = await ApiService.getCloudflareZones();
    cloudflareZones.value = res?.data?.data || [];
  } catch (e) {
    console.error("Failed to load Cloudflare zones:", e);
  } finally {
    configLoading.value = false;
  }
};

const onZoneChange = async (zoneId) => {
  if (!zoneId) return;
  const zone = cloudflareZones.value.find((z) => z.zone_id === zoneId);
  const domainSuffix = zone ? zone.name : "";
  try {
    await ApiService.tunnelServerUpdateConfig({
      cloudflare_zone_id: zoneId,
      domain_suffix: domainSuffix
    });
    serverConfig.value = { ...serverConfig.value, cloudflare_zone_id: zoneId, domain_suffix: domainSuffix };
  } catch (e) {
    console.error("Failed to update tunnel server config:", e);
  }
};

// --- Remote agents (control plane) ---
const agents = ref([]);
const agentAssignments = ref({}); // agentId -> assignments[]
const expandedAgentId = ref(null);
const isAssignmentModalActive = ref(false);
const assignmentMode = ref("create"); // create | edit
const assignmentAgentId = ref(null);
const assignmentSaving = ref(false);

const blankAssignment = () => ({
  id: null,
  domain: "",
  local_http_ip: "127.0.0.1",
  local_http_port: 80,
  local_tcp_ip: "",
  local_tcp_port: "",
  local_udp_ip: "",
  local_udp_port: "",
  source_bind_ip: "",
  host_rewrite: "",
  keepalive_interval_seconds: 5,
  auto_connect: true,
  enabled: true,
  ttl_minutes: 60,
  allowed_ips: ""
});
const assignmentForm = ref(blankAssignment());

// --- Tunnel users: open registration, admin approval -----------------------
const tunnelUsers = ref([]);
const loadTunnelUsers = async () => {
  try {
    const res = await ApiService.tunnelUsersList();
    tunnelUsers.value = res?.data?.data || [];
  } catch (e) {
    console.error("Failed to load tunnel users:", e);
  }
};
const pendingUserCount = computed(() => tunnelUsers.value.filter((u) => u.status === "pending").length);
const userAction = async (fn, u, confirmKey) => {
  if (confirmKey && !confirm(t(confirmKey, { email: u.email }))) return;
  try {
    await fn(u.id);
    await loadTunnelUsers();
  } catch (e) {
    toast.error(e.response?.data?.msg || e.message);
  }
};
const userStatusClass = (status) =>
  ({
    active: "bg-green-100 text-green-700 dark:bg-green-900/40 dark:text-green-300",
    pending: "bg-amber-100 text-amber-700 dark:bg-amber-900/40 dark:text-amber-300",
    disabled: "bg-slate-200 text-slate-600 dark:bg-slate-700 dark:text-slate-300"
  })[status] || "";

// --- Agent enrollment: one-time code typed on the device -------------------
const enrollment = ref(null); // { code, expires_at }
const createEnrollment = async () => {
  const label = prompt(t("tps.enrollLabelPrompt"), "") ?? null;
  if (label === null) return;
  try {
    const res = await ApiService.tunnelAgentEnrollmentCreate(label);
    enrollment.value = res?.data?.data || null;
  } catch (e) {
    toast.error(e.response?.data?.msg || e.message);
  }
};

const splitList = (text) =>
  (text || "")
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);

// Online agents by default; "offline" (pasif) and "all" on demand.
const agentFilter = ref("online");
const agentCounts = computed(() => {
  const online = agents.value.filter((a) => a.online).length;
  return { online, offline: agents.value.length - online, all: agents.value.length };
});
const filteredAgents = computed(() => {
  if (agentFilter.value === "online") return agents.value.filter((a) => a.online);
  if (agentFilter.value === "offline") return agents.value.filter((a) => !a.online);
  return agents.value;
});

const loadAgents = async () => {
  try {
    const res = await ApiService.tunnelAgentsList();
    agents.value = res?.data?.data || [];
  } catch (e) {
    console.error("Failed to load agents:", e);
  }
};

const loadAgentAssignments = async (agentId) => {
  try {
    const res = await ApiService.tunnelAgentAssignmentsList(agentId);
    agentAssignments.value = { ...agentAssignments.value, [agentId]: res?.data?.data || [] };
  } catch (e) {
    console.error("Failed to load assignments:", e);
  }
};

const toggleAgent = async (agent) => {
  if (expandedAgentId.value === agent.id) {
    expandedAgentId.value = null;
    return;
  }
  expandedAgentId.value = agent.id;
  await loadAgentAssignments(agent.id);
};

const deleteAgent = async (agent) => {
  if (!confirm(`Delete agent '${agent.label || agent.client_id}' and all its assignments?`)) return;
  try {
    await ApiService.tunnelAgentDelete(agent.id);
    toast.success(t("tps.agentDeleted"));
    await loadAgents();
  } catch (e) {
    toast.error(t("tps.agentDeleteFailed") + (e.response?.data?.msg || e.message));
  }
};

const openCreateAssignment = (agent) => {
  assignmentMode.value = "create";
  assignmentAgentId.value = agent.id;
  assignmentForm.value = blankAssignment();
  isAssignmentModalActive.value = true;
};

const openEditAssignment = (agentId, a) => {
  assignmentMode.value = "edit";
  assignmentAgentId.value = agentId;
  assignmentForm.value = {
    id: a.id,
    domain: a.domain,
    local_http_ip: a.local_http_ip || "",
    local_http_port: a.local_http_port || "",
    local_tcp_ip: a.local_tcp_ip || "",
    local_tcp_port: a.local_tcp_port || "",
    local_udp_ip: a.local_udp_ip || "",
    local_udp_port: a.local_udp_port || "",
    source_bind_ip: a.source_bind_ip || "",
    host_rewrite: a.host_rewrite || "",
    keepalive_interval_seconds: a.keepalive_interval_seconds ?? 30,
    auto_connect: !!a.auto_connect,
    enabled: !!a.enabled,
    // Empty keeps the current expiry; a number restarts the window.
    ttl_minutes: "",
    allowed_ips: (a.allowed_ips || []).join("\n")
  };
  isAssignmentModalActive.value = true;
};

const saveAssignment = async () => {
  const f = assignmentForm.value;
  const httpP = parseInt(f.local_http_port) || 0;
  const tcpP = parseInt(f.local_tcp_port) || 0;
  const udpP = parseInt(f.local_udp_port) || 0;
  if (httpP <= 0 && tcpP <= 0 && udpP <= 0) {
    toast.warning(t("tps.enterTarget"));
    return;
  }
  assignmentSaving.value = true;
  try {
    const payload = {
      local_http_ip: (f.local_http_ip || "").trim(),
      local_http_port: parseInt(f.local_http_port) || 0,
      local_tcp_ip: (f.local_tcp_ip || "").trim(),
      local_tcp_port: parseInt(f.local_tcp_port) || 0,
      local_udp_ip: (f.local_udp_ip || "").trim(),
      local_udp_port: parseInt(f.local_udp_port) || 0,
      source_bind_ip: (f.source_bind_ip || "").trim(),
      host_rewrite: (f.host_rewrite || "").trim(),
      keepalive_interval_seconds: parseInt(f.keepalive_interval_seconds) || 0,
      auto_connect: !!f.auto_connect,
      enabled: !!f.enabled,
      allowed_ips: splitList(f.allowed_ips)
    };
    if (f.ttl_minutes !== "" && f.ttl_minutes != null) {
      payload.ttl_minutes = parseInt(f.ttl_minutes) || 0;
    }
    if (assignmentMode.value === "edit") {
      await ApiService.tunnelAgentAssignmentUpdate(assignmentAgentId.value, f.id, payload);
    } else {
      await ApiService.tunnelAgentAssignmentCreate(assignmentAgentId.value, payload);
    }
    isAssignmentModalActive.value = false;
    await loadAgentAssignments(assignmentAgentId.value);
    toast.success(t("tps.assignmentSaved"));
  } catch (e) {
    toast.error(t("common.saveFailed") + (e.response?.data?.msg || e.message));
  } finally {
    assignmentSaving.value = false;
  }
};

const toggleAssignmentAutoConnect = async (agentId, a) => {
  try {
    await ApiService.tunnelAgentAssignmentUpdate(agentId, a.id, { auto_connect: !a.auto_connect });
    await loadAgentAssignments(agentId);
  } catch (e) {
    toast.error(t("common.updateFailed") + (e.response?.data?.msg || e.message));
  }
};

const deleteAssignment = async (agentId, a) => {
  if (!confirm(`Delete assignment for '${a.domain}'?`)) return;
  try {
    await ApiService.tunnelAgentAssignmentDelete(agentId, a.id);
    await loadAgentAssignments(agentId);
    toast.success(t("tps.assignmentDeleted"));
  } catch (e) {
    toast.error(t("common.deleteFailed") + (e.response?.data?.msg || e.message));
  }
};

const formatSeen = (ts) => {
  if (!ts) return "—";
  return new Date(ts).toLocaleString();
};

onMounted(() => {
  loadConfig();
  loadZones();
  tunnelList();
  loadAgents();
  loadTunnelUsers();
});
</script>

<template>
  <div class="space-y-8">
    <div
      class="bg-gradient-to-r from-purple-600 via-indigo-600 to-blue-600 rounded-2xl p-8 text-white shadow-lg"
    >
      <div class="flex flex-col lg:flex-row lg:items-center lg:justify-between">
        <div>
          <h1
            class="text-3xl lg:text-4xl font-bold mb-2 flex items-center"
          >
            <BaseIcon :path="mdiServerNetwork" size="40" class="mr-4" />
            {{ t('tps.title') }}
          </h1>
          <p class="text-purple-100 text-lg">
            {{ t('tps.subtitle') }}
          </p>
        </div>
        <div class="mt-6 lg:mt-0 flex space-x-3">
          <BaseButton
            :label="t('common.refresh')"
            :icon="mdiRefresh"
            color="white"
            outline
            :disabled="loading"
            class="shadow-lg hover:shadow-xl transform hover:scale-105 transition-all duration-200"
            @click="tunnelList"
          />
        </div>
      </div>
    </div>

    <CardBox class="mb-6">
      <FormField :label="t('tps.tunnelServer')" :help="t('tps.tunnelServerHelp')">
        <div class="flex flex-wrap items-center gap-6">
          <label class="flex items-center gap-2 cursor-pointer">
            <input
              type="checkbox"
              :checked="serverConfig.enabled"
              :disabled="configSaving"
              class="rounded border-slate-300 dark:border-slate-600"
              @change="saveConfigField({ enabled: $event.target.checked })"
            />
            <span class="text-slate-700 dark:text-slate-200">{{ t('tps.tunnelServerEnabled') }}</span>
          </label>
          <div class="flex items-center gap-2">
            <label for="cloudflare-zone" class="text-slate-700 dark:text-slate-200 shrink-0">{{ t('tps.cloudflareZone') }}</label>
            <select
              id="cloudflare-zone"
              :value="serverConfig.cloudflare_zone_id"
              class="rounded-lg border border-slate-300 dark:border-slate-600 bg-white dark:bg-slate-800 px-3 py-2 text-slate-700 dark:text-slate-200 min-w-[180px]"
              :disabled="configLoading || configSaving"
              @change="onZoneChange(($event.target).value)"
            >
              <option value="">{{ t('tps.selectZone') }}</option>
              <option
                v-for="z in cloudflareZones"
                :key="z.zone_id"
                :value="z.zone_id"
              >
                {{ z.name }}
              </option>
            </select>
          </div>
        </div>
      </FormField>
    </CardBox>

    <div class="grid grid-cols-1 md:grid-cols-3 gap-6">
      <CardBox
        class="bg-gradient-to-br from-purple-50 to-purple-100 dark:from-purple-900/20 dark:to-purple-800/20 border-purple-200 dark:border-purple-700"
      >
        <div class="flex items-center justify-between">
          <div>
            <div class="text-2xl font-bold text-purple-600 dark:text-purple-400">
              {{ tunnelStats.total }}
            </div>
            <div class="text-sm text-purple-600/70 dark:text-purple-400/70">
              {{ t('tps.totalDomains') }}
            </div>
          </div>
          <BaseIcon :path="mdiServerNetwork" size="48" class="text-purple-500 opacity-20" />
        </div>
      </CardBox>
      <CardBox
        class="bg-gradient-to-br from-emerald-50 to-emerald-100 dark:from-emerald-900/20 dark:to-emerald-800/20 border-emerald-200 dark:border-emerald-700"
      >
        <div class="flex items-center justify-between">
          <div>
            <div class="text-2xl font-bold text-emerald-600 dark:text-emerald-400">
              {{ tunnelStats.active }}
            </div>
            <div class="text-sm text-emerald-600/70 dark:text-emerald-400/70">
              {{ t('tps.activeConnected') }}
            </div>
          </div>
          <BaseIcon :path="mdiConnection" size="48" class="text-emerald-500 opacity-20" />
        </div>
      </CardBox>
      <CardBox
        class="bg-gradient-to-br from-slate-50 to-slate-100 dark:from-slate-800/40 dark:to-slate-700/40 border-slate-200 dark:border-slate-600"
      >
        <div class="flex items-center justify-between">
          <div>
            <div class="text-2xl font-bold text-slate-600 dark:text-slate-300">
              {{ tunnelStats.total - tunnelStats.active }}
            </div>
            <div class="text-sm text-slate-500 dark:text-slate-400">
              {{ t('tps.notConnected') }}
            </div>
          </div>
          <BaseIcon :path="mdiTunnel" size="48" class="text-slate-400 opacity-30" />
        </div>
      </CardBox>
    </div>

    <CardBox>
      <SectionTitleLineWithButton
        :icon="mdiConnection"
        :title="t('tps.tunnelDomains')"
        main
      >
        <div class="flex flex-col gap-3 md:flex-row md:items-center">
          <div class="w-full md:w-64">
            <FormControl
              v-model="searchQuery"
              :icon="mdiMagnify"
              :placeholder="t('tps.searchDomains')"
            />
          </div>
          <BaseButton
            :icon="layoutToggleIcon"
            :label="layoutToggleLabel"
            color="lightDark"
            outline
            class="shrink-0"
            @click="toggleLayout"
          />
          <BaseButton
            :icon="mdiRefresh"
            color="info"
            rounded-full
            :disabled="loading"
            class="shadow-sm hover:shadow-md"
            @click="tunnelList"
          />
        </div>
      </SectionTitleLineWithButton>

      <div v-if="loading" class="text-center py-12">
        <div
          class="inline-block animate-spin rounded-full h-8 w-8 border-b-2 border-purple-600"
        />
        <p class="text-slate-500 dark:text-slate-400 mt-4">
          {{ t('tps.loadingDomains') }}
        </p>
      </div>

      <div
        v-else-if="filteredItems.length === 0"
        class="text-center py-12"
      >
        <BaseIcon
          :path="mdiTunnel"
          size="64"
          class="mx-auto text-slate-300 dark:text-slate-600 mb-4"
        />
        <p class="text-slate-500 dark:text-slate-400 mb-4">
          {{
            searchQuery
              ? t('tps.noDomainsMatch')
              : t('tps.noDomains')
          }}
        </p>
      </div>

      <div v-else :class="layoutClass">
        <div
          v-for="tunnel in paginatedItems"
          :key="tunnel.id"
          class="p-6 bg-slate-50 dark:bg-slate-800/50 rounded-xl hover:bg-slate-100 dark:hover:bg-slate-700/50 transition-colors flex flex-col h-full"
        >
          <div
            class="flex flex-col gap-6 lg:flex-row lg:items-start lg:justify-between"
          >
            <div class="flex items-start gap-4 flex-1">
              <div class="flex-shrink-0">
                <div
                  class="w-12 h-12 bg-gradient-to-br from-purple-500 to-indigo-600 rounded-xl flex items-center justify-center"
                >
                  <BaseIcon :path="mdiTunnel" size="24" class="text-white" />
                </div>
              </div>
              <div class="space-y-2 flex-1">
                <h3 class="font-semibold text-lg flex items-center flex-wrap gap-2">
                  <BaseIcon :path="mdiEarth" size="20" class="text-blue-500" />
                  {{ tunnel.domain }}
                  <span
                    v-if="tunnel.active"
                    class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-xs font-medium bg-emerald-100 text-emerald-800 dark:bg-emerald-900/50 dark:text-emerald-200"
                    :title="tunnel.status_summary"
                  >
                    <BaseIcon :path="mdiCircle" size="10" class="fill-current" />
                    {{ t('tps.active') }}
                  </span>
                  <span
                    v-else-if="tunnel.started"
                    class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-xs font-medium bg-amber-100 text-amber-800 dark:bg-amber-900/50 dark:text-amber-200"
                    :title="tunnel.status_summary"
                  >
                    {{ t('tps.localClientRunning') }}
                  </span>
                  <span
                    v-else
                    class="inline-flex items-center px-2 py-0.5 rounded-full text-xs font-medium bg-slate-100 text-slate-600 dark:bg-slate-700 dark:text-slate-300"
                    :title="tunnel.status_summary"
                  >
                    {{ t('tps.idle') }}
                  </span>
                </h3>
                <div class="flex flex-wrap items-center gap-x-4 gap-y-2 text-sm text-slate-500 dark:text-slate-400">
                  <span class="flex items-center gap-1" :title="t('tps.owner') + ': ' + (tunnel.owner_label || '—')">
                    <BaseIcon :path="mdiAccount" size="14" class="shrink-0" />
                    <span class="font-medium text-slate-600 dark:text-slate-300">{{ tunnel.owner_label || "—" }}</span>
                  </span>
                  <span class="flex items-center">
                    <BaseIcon :path="mdiEthernet" size="16" class="mr-1 shrink-0" />
                    {{ t('tps.portLabel') }}: {{ tunnel.port }}
                  </span>
                  <span
                    v-if="protoHas(tunnel, 'tcp')"
                    class="inline-flex items-center px-2 py-0.5 rounded text-xs font-medium bg-amber-100 text-amber-800 dark:bg-amber-900/40 dark:text-amber-300"
                  >
                    TCP
                  </span>
                  <span
                    v-if="protoHas(tunnel, 'udp')"
                    class="inline-flex items-center px-2 py-0.5 rounded text-xs font-medium bg-cyan-100 text-cyan-800 dark:bg-cyan-900/40 dark:text-cyan-300"
                  >
                    UDP
                  </span>
                  <span
                    v-if="protoHas(tunnel, 'http')"
                    class="inline-flex items-center px-2 py-0.5 rounded text-xs font-medium bg-emerald-100 text-emerald-800 dark:bg-emerald-900/40 dark:text-emerald-300"
                  >
                    {{ tunnel.protocol === "https" ? "HTTPS" : "HTTP" }}
                  </span>
                </div>
                <p v-if="tunnel.status_summary" class="text-xs text-slate-500 dark:text-slate-400">
                  {{ tunnel.status_summary }}
                </p>
                <div class="flex flex-wrap gap-x-4 gap-y-1 text-xs text-slate-500 dark:text-slate-400">
                  <span>{{ t('tps.created') }}: {{ formatDate(tunnel.UpdatedAt || tunnel.created_at) }}</span>
                  <span v-if="tunnel.last_used_at">{{ t('tps.lastUsed') }}: {{ formatDate(tunnel.last_used_at) }}</span>
                </div>
                <!-- {{ t('tps.howToConnect') }} -->
                <div class="mt-4 pt-4 border-t border-slate-200 dark:border-slate-600">
                  <p class="text-xs font-medium text-slate-500 dark:text-slate-400 mb-2">
                    {{ t('tps.howToConnect') }}
                  </p>
                  <div class="space-y-2">
                    <div
                      v-for="line in getConnectionLines(tunnel)"
                      :key="line.label"
                      class="flex flex-col gap-1"
                    >
                      <div class="flex items-center gap-2 flex-wrap">
                        <span class="text-xs font-medium text-slate-600 dark:text-slate-300">{{ line.label }}:</span>
                        <code class="text-xs bg-slate-200 dark:bg-slate-700 px-2 py-1 rounded flex-1 min-w-0 truncate max-w-full">
                          {{ line.value }}
                        </code>
                        <BaseButton
                          :icon="mdiContentCopy"
                          color="lightDark"
                          small
                          :title="t('common.copy')"
                          @click="copyConnection(line.value)"
                        />
                      </div>
                      <p class="text-xs text-slate-500 dark:text-slate-400 pl-0">
                        {{ line.desc }}
                      </p>
                    </div>
                  </div>
                </div>
              </div>
            </div>
            <div
              class="mt-6 flex flex-wrap items-center justify-end gap-2"
            >
              <BaseButton
                :icon="mdiDelete"
                color="danger"
                small
                :title="t('common.delete')"
                @click="deleteModal(tunnel)"
              />
            </div>
          </div>
        </div>
      </div>

      <div
        v-if="filteredItems.length > 0"
        class="flex flex-col gap-4 md:flex-row md:items-center md:justify-between mt-6 px-6 pb-4"
      >
        <div class="text-sm text-slate-500 dark:text-slate-400">
          {{ paginationInfo }}
        </div>
        <div class="flex items-center gap-2">
          <BaseButton
            :icon="mdiChevronLeft"
            color="lightDark"
            small
            :disabled="currentPage === 1"
            @click="prevPage"
          />
          <div class="flex flex-wrap gap-1">
            <BaseButton
              v-for="page in pages"
              :key="page"
              :label="String(page)"
              color="lightDark"
              small
              :active="page === currentPage"
              @click="goToPage(page)"
            />
          </div>
          <BaseButton
            :icon="mdiChevronRight"
            color="lightDark"
            small
            :disabled="currentPage === totalPages"
            @click="nextPage"
          />
        </div>
      </div>
    </CardBox>

    <!-- Tunnel users: registration is open, every account waits for approval -->
    <CardBox>
      <SectionTitleLineWithButton :icon="mdiServerNetwork" :title="t('tps.usersTitle')" main>
        <div class="flex items-center gap-2">
          <span v-if="pendingUserCount" class="px-2 py-0.5 rounded text-xs font-medium bg-amber-100 text-amber-700 dark:bg-amber-900/40 dark:text-amber-300">
            {{ t('tps.pendingCount', { n: pendingUserCount }) }}
          </span>
          <BaseButton :icon="mdiRefresh" color="info" small :label="t('common.refresh')" @click="loadTunnelUsers" />
        </div>
      </SectionTitleLineWithButton>
      <div v-if="!tunnelUsers.length" class="text-center py-6 text-slate-500">{{ t('tps.noUsers') }}</div>
      <table v-else class="min-w-full text-sm">
        <thead>
          <tr class="text-left text-slate-500">
            <th class="py-1 pr-3">{{ t('tps.thEmail') }}</th>
            <th class="py-1 pr-3">{{ t('tps.thStatus') }}</th>
            <th class="py-1 pr-3">{{ t('tps.thDomains') }}</th>
            <th class="py-1 pr-3">{{ t('tps.thRegistered') }}</th>
            <th class="py-1 pr-3 text-right">{{ t('common.actions') }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="u in tunnelUsers" :key="u.id" class="border-t border-slate-200 dark:border-slate-700">
            <td class="py-2 pr-3 font-mono">{{ u.email }}</td>
            <td class="py-2 pr-3">
              <span class="px-2 py-0.5 rounded text-xs font-medium" :class="userStatusClass(u.status)">
                {{ t('tps.userStatus.' + u.status) }}
              </span>
            </td>
            <td class="py-2 pr-3">{{ u.domain_count }}</td>
            <td class="py-2 pr-3 text-xs text-slate-500">{{ formatSeen(u.created_at) }}</td>
            <td class="py-2 pr-3 text-right">
              <div class="inline-flex gap-2">
                <BaseButton
                  v-if="u.status !== 'active'"
                  color="success"
                  small
                  :label="t('tps.approve')"
                  @click="userAction(ApiService.tunnelUserApprove.bind(ApiService), u)"
                />
                <BaseButton
                  v-if="u.status === 'active'"
                  color="warning"
                  small
                  :label="t('tps.disable')"
                  @click="userAction(ApiService.tunnelUserDisable.bind(ApiService), u, 'tps.disableConfirm')"
                />
                <BaseButton
                  :icon="mdiDelete"
                  color="danger"
                  small
                  @click="userAction(ApiService.tunnelUserDelete.bind(ApiService), u, 'tps.deleteUserConfirm')"
                />
              </div>
            </td>
          </tr>
        </tbody>
      </table>
    </CardBox>

    <!-- Remote Agents (control plane) -->
    <CardBox>
      <SectionTitleLineWithButton :icon="mdiServerNetwork" :title="t('tps.remoteAgents')" main>
        <div class="flex items-center gap-2">
          <div class="inline-flex rounded-lg border border-slate-200 dark:border-slate-700 overflow-hidden text-sm" role="group">
            <button
              v-for="f in ['online', 'offline', 'all']"
              :key="f"
              type="button"
              :aria-pressed="agentFilter === f"
              :class="[
                'px-3 py-1.5 transition-colors',
                agentFilter === f
                  ? 'bg-slate-800 text-white dark:bg-slate-200 dark:text-slate-900'
                  : 'text-slate-600 dark:text-slate-300 hover:bg-slate-100 dark:hover:bg-slate-800',
              ]"
              @click="agentFilter = f"
            >
              {{ t('tps.agentFilter.' + f) }} <span class="opacity-60">{{ agentCounts[f] }}</span>
            </button>
          </div>
          <BaseButton :icon="mdiPlus" color="success" small :label="t('tps.addAgent')" @click="createEnrollment" />
          <BaseButton :icon="mdiRefresh" color="info" small :label="t('common.refresh')" @click="loadAgents" />
        </div>
      </SectionTitleLineWithButton>

      <div v-if="enrollment" class="mb-4 rounded-lg border border-green-300 dark:border-green-700 bg-green-50 dark:bg-green-900/20 p-4">
        <p class="text-sm mb-2">{{ t('tps.enrollCodeHint') }}</p>
        <div class="flex items-center gap-2">
          <code class="text-lg font-mono tracking-wider bg-white dark:bg-slate-800 px-3 py-1 rounded">{{ enrollment.code }}</code>
          <BaseButton :icon="mdiContentCopy" color="lightDark" small @click="copyConnection(enrollment.code)" />
        </div>
        <p class="text-xs text-slate-500 mt-2">{{ t('tps.enrollCodeExpires', { at: formatSeen(enrollment.expires_at) }) }}</p>
      </div>

      <div v-if="!filteredAgents.length" class="text-center py-10 text-slate-500">
        {{ t('tps.agentFilterEmpty.' + agentFilter) }}
        <button type="button" class="ml-1 underline text-slate-700 dark:text-slate-300" @click="agentFilter = 'all'">
          {{ t('tps.showAllAgents') }}
        </button>
      </div>

      <div v-else class="space-y-3">
        <div
          v-for="agent in filteredAgents"
          :key="agent.id"
          class="border border-slate-200 dark:border-slate-700 rounded-xl overflow-hidden"
        >
          <div class="flex items-center justify-between p-4 gap-3">
            <div class="flex items-center gap-3 min-w-0">
              <BaseIcon
                :path="mdiCircle"
                size="14"
                :class="agent.online ? 'text-green-500' : 'text-slate-400'"
              />
              <div class="min-w-0">
                <div class="font-semibold truncate">
                  {{ agent.label || agent.client_id }}
                  <span class="text-xs text-slate-400 font-normal">({{ agent.online ? t("tps.online") : t("tps.offline") }})</span>
                </div>
                <div class="text-xs text-slate-500 truncate">
                  {{ agent.client_id }} · {{ t('tps.lastSeen') }} {{ formatSeen(agent.last_seen_at) }}
                </div>
              </div>
            </div>
            <div class="flex items-center gap-2 shrink-0">
              <BaseButton :icon="mdiConnection" color="success" small :label="t('tps.assignTunnel')" @click="openCreateAssignment(agent)" />
              <BaseButton
                :icon="expandedAgentId === agent.id ? mdiChevronLeft : mdiChevronRight"
                color="lightDark"
                small
                @click="toggleAgent(agent)"
              />
              <BaseButton :icon="mdiDelete" color="danger" small @click="deleteAgent(agent)" />
            </div>
          </div>

          <div v-if="expandedAgentId === agent.id" class="border-t border-slate-200 dark:border-slate-700 p-4 bg-slate-50 dark:bg-slate-800/40">
            <div v-if="!(agentAssignments[agent.id] || []).length" class="text-sm text-slate-500 py-2">
              {{ t('tps.noTunnelsAssigned') }}
            </div>
            <table v-else class="min-w-full text-sm">
              <thead>
                <tr class="text-left text-slate-500">
                  <th class="py-1 pr-3">{{ t('tps.thDomain') }}</th>
                  <th class="py-1 pr-3">{{ t('tps.thTarget') }}</th>
                  <th class="py-1 pr-3">{{ t('tps.thAuto') }}</th>
                  <th class="py-1 pr-3">{{ t('tps.thExpires') }}</th>
                  <th class="py-1 pr-3 text-right">{{ t('common.actions') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="a in agentAssignments[agent.id]" :key="a.id" class="border-t border-slate-200 dark:border-slate-700">
                  <td class="py-2 pr-3 font-mono">{{ a.domain }}</td>
                  <td class="py-2 pr-3 font-mono text-xs text-slate-500">
                    <span v-if="a.local_http_port">{{ a.local_http_ip }}:{{ a.local_http_port }} (http)</span>
                    <span v-if="a.local_tcp_port"> · {{ a.local_tcp_ip }}:{{ a.local_tcp_port }} (tcp)</span>
                    <span v-if="a.local_udp_port"> · {{ a.local_udp_ip }}:{{ a.local_udp_port }} (udp)</span>
                  </td>
                  <td class="py-2 pr-3">
                    <button
                      type="button"
                      class="px-2 py-0.5 rounded text-xs font-medium"
                      :class="a.auto_connect ? 'bg-green-100 text-green-700 dark:bg-green-900/40 dark:text-green-300' : 'bg-slate-200 text-slate-500 dark:bg-slate-700'"
                      @click="toggleAssignmentAutoConnect(agent.id, a)"
                    >
                      {{ a.auto_connect ? "ON" : "OFF" }}
                    </button>
                  </td>
                  <td class="py-2 pr-3 text-xs text-slate-500">
                    {{ a.expires_at ? formatSeen(a.expires_at) : t('tps.noExpiry') }}
                    <div v-if="(a.allowed_ips || []).length" class="font-mono">{{ a.allowed_ips.join(', ') }}</div>
                  </td>
                  <td class="py-2 pr-3 text-right">
                    <div class="inline-flex gap-2">
                      <BaseButton :icon="mdiRefresh" color="info" small :title="t('common.edit')" @click="openEditAssignment(agent.id, a)" />
                      <BaseButton :icon="mdiDelete" color="danger" small :title="t('common.delete')" @click="deleteAssignment(agent.id, a)" />
                    </div>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>
    </CardBox>
  </div>

  <!-- Assignment Create/Edit Modal -->
  <CardBoxModal
    v-model="isAssignmentModalActive"
    :title="assignmentMode === 'edit' ? t('tps.editAssignment') : t('tps.assignTunnelTitle')"
    :button-label="assignmentSaving ? t('common.saving') : t('common.save')"
    has-cancel
    @confirm="saveAssignment"
  >
    <div class="space-y-3">
      <p v-if="assignmentMode === 'edit'" class="text-xs text-slate-500">
        {{ t('tps.domainPrefix') }} <span class="font-mono">{{ assignmentForm.domain }}</span>
      </p>
      <p v-else class="text-xs text-slate-500">
        {{ t('tps.autoDomainHint') }}
      </p>
      <div class="grid grid-cols-2 gap-3">
        <FormField :label="t('tps.httpIp')">
          <FormControl v-model="assignmentForm.local_http_ip" placeholder="127.0.0.1" />
        </FormField>
        <FormField :label="t('tps.httpPort')">
          <FormControl v-model="assignmentForm.local_http_port" type="number" placeholder="80" />
        </FormField>
        <FormField :label="t('tps.tcpIp')">
          <FormControl v-model="assignmentForm.local_tcp_ip" :placeholder="t('tps.optional')" />
        </FormField>
        <FormField :label="t('tps.tcpPort')">
          <FormControl v-model="assignmentForm.local_tcp_port" type="number" placeholder="" />
        </FormField>
        <FormField :label="t('tps.udpIp')">
          <FormControl v-model="assignmentForm.local_udp_ip" :placeholder="t('tps.optional')" />
        </FormField>
        <FormField :label="t('tps.udpPort')">
          <FormControl v-model="assignmentForm.local_udp_port" type="number" placeholder="" />
        </FormField>
      </div>
      <p class="text-xs text-slate-500">
        {{ t('tps.targetHint') }}
      </p>
      <div class="grid grid-cols-2 gap-3">
        <FormField :label="t('tps.sourceBindIp')">
          <FormControl v-model="assignmentForm.source_bind_ip" :placeholder="t('tps.optional')" />
        </FormField>
        <FormField :label="t('tps.keepalive')">
          <FormControl v-model="assignmentForm.keepalive_interval_seconds" type="number" placeholder="30" />
        </FormField>
      </div>
      <FormField :label="t('tps.hostRewrite')">
        <FormControl v-model="assignmentForm.host_rewrite" :placeholder="t('tps.hostRewritePlaceholder')" />
      </FormField>
      <div class="grid grid-cols-2 gap-3">
        <FormField :label="t('tps.ttlMinutes')" :help="assignmentMode === 'edit' ? t('tps.ttlEditHelp') : t('tps.ttlHelp')">
          <FormControl v-model="assignmentForm.ttl_minutes" type="number" placeholder="60" />
        </FormField>
        <FormField :label="t('tps.allowedIps')" :help="t('tps.allowedIpsHelp')">
          <FormControl v-model="assignmentForm.allowed_ips" type="textarea" placeholder="203.0.113.7&#10;198.51.100.0/24" />
        </FormField>
      </div>
      <label class="inline-flex items-center gap-2 cursor-pointer">
        <input v-model="assignmentForm.auto_connect" type="checkbox" class="form-checkbox" />
        <span class="text-sm">{{ t('tps.autoConnect') }}</span>
      </label>
      <br />
      <label class="inline-flex items-center gap-2 cursor-pointer">
        <input v-model="assignmentForm.enabled" type="checkbox" class="form-checkbox" />
        <span class="text-sm">{{ t('common.enabled') }}</span>
      </label>
    </div>
  </CardBoxModal>

  <!-- Delete Confirmation Modal -->
  <CardBoxModal
    v-model="isDeleteModalActive"
    :title="t('tps.deleteDomain')"
    button="danger"
    :button-label="t('common.delete')"
    has-cancel
    @confirm="deleteSubmit"
  >
    <div v-if="selectedTunnel" class="space-y-4">
      <div
        class="bg-red-50 dark:bg-red-900/20 p-4 rounded-lg"
      >
        <h4
          class="font-semibold text-red-800 dark:text-red-200"
        >
          {{ selectedTunnel.domain }}
        </h4>
        <p class="text-sm text-red-600 dark:text-red-300 mt-1">
          {{ t('tps.portLabel') }}: {{ selectedTunnel.port }}
        </p>
      </div>
      <p class="text-slate-600 dark:text-slate-400">
        {{ t('tps.deleteDomainText') }}
      </p>
    </div>
  </CardBoxModal>
</template>

<style scoped>
.animate-spin {
  animation: spin 1s linear infinite;
}
@keyframes spin {
  from {
    transform: rotate(0deg);
  }
  to {
    transform: rotate(360deg);
  }
}
</style>
