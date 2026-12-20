import axios from "axios";
import VueAxios from "vue-axios";

// Calls to other servers (tunnel federation login/register) use their own
// axios instance: the panel's interceptors, which add the panel JWT, never
// run for them.
const externalAxios = axios.create();

const REDOCK_JWT_KEY = 'redock_jwt';
const REDOCK_REFRESH_KEY = 'redock_refresh';
const TUNNEL_TOKEN_KEY = 'tunnel_token';
const TUNNEL_SERVER_TOKEN_KEY = 'tunnel_server_token';

/**
 * @description service to call HTTP request via Axios
 */
class ApiService {
  static vueInstance;
  static defaultPort = 6001;

  static init(app) {
    ApiService.vueInstance = app;
    ApiService.vueInstance.use(VueAxios, axios);
    ApiService.setupInterceptors();
  }

  static setHeader() {
    ApiService.vueInstance.axios.defaults.headers.common["Accept"] = "application/json";
  }

  static getJWT() {
    return localStorage.getItem(REDOCK_JWT_KEY) || '';
  }

  static getRefreshToken() {
    return localStorage.getItem(REDOCK_REFRESH_KEY) || '';
  }

  static setJWT(access, refresh = '') {
    if (access) localStorage.setItem(REDOCK_JWT_KEY, access);
    // refresh undefined ise mevcut refresh'e dokunma (bazı çağrılar sadece access geçebilir)
    if (refresh !== undefined) {
      if (refresh) localStorage.setItem(REDOCK_REFRESH_KEY, refresh);
      else localStorage.removeItem(REDOCK_REFRESH_KEY);
    }
  }

  static clearJWT() {
    localStorage.removeItem(REDOCK_JWT_KEY);
    localStorage.removeItem(REDOCK_REFRESH_KEY);
  }

  static getTunnelToken() {
    return localStorage.getItem(TUNNEL_TOKEN_KEY) || '';
  }

  static setTunnelToken(token) {
    if (token) localStorage.setItem(TUNNEL_TOKEN_KEY, token);
    else localStorage.removeItem(TUNNEL_TOKEN_KEY);
  }

  static clearTunnelToken() {
    localStorage.removeItem(TUNNEL_TOKEN_KEY);
  }

  static getTunnelServerToken() {
    return localStorage.getItem(TUNNEL_SERVER_TOKEN_KEY) || '';
  }

  static setTunnelServerToken(token) {
    if (token) localStorage.setItem(TUNNEL_SERVER_TOKEN_KEY, token);
    else localStorage.removeItem(TUNNEL_SERVER_TOKEN_KEY);
  }

  static clearTunnelServerToken() {
    localStorage.removeItem(TUNNEL_SERVER_TOKEN_KEY);
  }

  /** Federation: seçilen harici tünel sunucusu için baseURL + token (bu origin'e gitmesi gereken isteklerde kullanılmaz). */
  static _tunnelServerContext = { baseURL: '', token: null };

  static setTunnelServerContext(ctx) {
    ApiService._tunnelServerContext = ctx || { baseURL: '', token: null };
  }

  static getTunnelServerContext() {
    return ApiService._tunnelServerContext;
  }

  /**
   * True when url points at this panel's own backend: a relative path, or an
   * absolute URL on the same host (any port: the dev server on 5173 talks to
   * 6001). Tokens are only ever attached to those; a request to any other host
   * (an external tunnel server, a URL that came from a query string) must not
   * carry the panel JWT.
   */
  static isOwnBackend(url, baseURL) {
    try {
      const target = new URL(url || '', baseURL || window.location.href);
      return target.hostname === window.location.hostname;
    } catch {
      return false;
    }
  }

  static setupInterceptors() {
    ApiService.vueInstance.axios.interceptors.request.use((config) => {
      const url = config.url || '';
      if (!ApiService.isOwnBackend(url, config.baseURL)) {
        delete config.headers.Authorization;
        delete config.headers['X-Tunnel-Token'];
        return config;
      }
      const jwt = ApiService.getJWT();
      const tunnelToken = ApiService.getTunnelToken();
      const tunnelServerToken = ApiService.getTunnelServerToken();
      const isTunnelServerOrClient = url.includes('/tunnel/server/') || url.includes('/tunnel/client/');
      // tunnel/server/* ve tunnel/client/* sadece Redock JWT ile
      if (isTunnelServerOrClient && jwt) {
        config.headers.Authorization = `Bearer ${jwt}`;
      } else if (isTunnelServerOrClient && tunnelServerToken) {
        config.headers.Authorization = `Bearer ${tunnelServerToken}`;
      } else if (jwt) {
        config.headers.Authorization = `Bearer ${jwt}`;
      }
      if (tunnelToken && url.includes('/tunnel/') && !isTunnelServerOrClient) {
        config.headers['X-Tunnel-Token'] = tunnelToken;
      }
      return config;
    });

    ApiService.vueInstance.axios.interceptors.response.use(
      (response) => response,
      async (error) => {
        if (!error.response || error.response.status !== 401) {
          return Promise.reject(error);
        }
        const url = error.config?.url || '';
        const isTunnelProxy = url.includes('/tunnel/client/proxy/');
        // Internal proxy 401 = harici tünel token geçersiz; credential backend'de silindi, context temizle ki OAuth2 tekrar çalışsın
        if (isTunnelProxy) {
          ApiService.setTunnelServerContext(null);
          return Promise.reject(error);
        }
        const isTunnelRequest = url.includes('/tunnel/');
        if (isTunnelRequest) {
          return Promise.reject(error);
        }
        // Retry sonrası yine 401 = döngüye girme, login'e at.
        if (error.config?._retriedAfterRefresh) {
          ApiService.clearJWT();
          if (!window.location.hash.includes('/login') && !window.location.pathname.includes('/login')) {
            window.location.hash = '#/login';
          }
          return Promise.reject(error);
        }
        // Renew endpoint 401 = refresh başarısız; login'e at.
        const isRenewRequest = (error.config?.url || '').includes('/token/renew');
        if (isRenewRequest) {
          ApiService.clearJWT();
          if (!window.location.hash.includes('/login') && !window.location.pathname.includes('/login')) {
            window.location.hash = '#/login';
          }
          return Promise.reject(error);
        }
        const refreshToken = ApiService.getRefreshToken();
        if (!refreshToken) {
          ApiService.clearJWT();
          if (!window.location.hash.includes('/login') && !window.location.pathname.includes('/login')) {
            window.location.hash = '#/login';
          }
          return Promise.reject(error);
        }
        const baseURL = window.location.protocol + '//' + window.location.hostname + (window.location.port == '5173' ? ':6001' : (window.location.port !== '' ? ':' + window.location.port : ''));
        const doRefresh = () =>
          ApiService.vueInstance.axios
            .post(baseURL + '/api/v1/token/renew', { refresh_token: refreshToken }, { _isRenewRequest: true })
            .then((res) => {
              const data = res.data;
              if (data?.tokens?.access) {
                return { access: data.tokens.access, refresh: data.tokens.refresh || '' };
              }
              throw new Error('Renew failed');
            });
        // Aynı anda gelen tüm 401'ler tek bir refresh'i bekler; refresh bitince hepsi yeni token ile retry edilir.
        if (!ApiService._refreshingPromise) {
          ApiService._refreshingPromise = doRefresh().catch((e) => {
            ApiService._refreshingPromise = null;
            ApiService.clearJWT();
            if (!window.location.hash.includes('/login') && !window.location.pathname.includes('/login')) {
              window.location.hash = '#/login';
            }
            throw e;
          });
        }
        const retryPromise = ApiService._refreshingPromise.then((tokens) => {
          ApiService.setJWT(tokens.access, tokens.refresh);
          error.config.headers = error.config.headers || {};
          error.config.headers.Authorization = 'Bearer ' + tokens.access;
          error.config._retriedAfterRefresh = true;
          return ApiService.vueInstance.axios.request(error.config);
        });
        // Bu isteğin retry'ı bittikten sonra _refreshingPromise'ı sıfırla; böylece sonraki 401'ler yeni refresh tetikler.
        return retryPromise
          .catch(() => Promise.reject(error))
          .finally(() => {
            ApiService._refreshingPromise = null;
          });
      }
    );

    ApiService.vueInstance.axios.interceptors.request.use(async (config) => {
      if (config.skipPrecheck) return config;
      if (window.location.hash.includes('/login') || window.location.pathname.includes('/login')) {
        return config;
      }
      const jwt = ApiService.getJWT();
      if (!jwt) {
        window.location.hash = '#/login';
        return config;
      }
      return config;
    });
  }

  static mergeOptions(options, skipPrecheck = false) {
    let merged = { ...options };
    if (skipPrecheck) merged.skipPrecheck = true;
    return merged;
  }

  static get(resource, { slug = "", params = {}, options = {}, skipPrecheck = false } = {}) {
    let url = window.location.protocol + '//' + window.location.hostname + (window.location.port == '5173' ? ':6001' : (window.location.port !== '' ? ':' + window.location.port : '')) + resource;
    if (slug) url += '/' + slug;
    return ApiService.vueInstance.axios.get(url, { ...ApiService.mergeOptions(options, skipPrecheck), params });
  }

  static post(resource, data = {}, { options = {}, skipPrecheck = false } = {}) {
    let url = window.location.protocol + '//' + window.location.hostname + (window.location.port == '5173' ? ':6001' : (window.location.port !== '' ? ':' + window.location.port : '')) + resource;
    return ApiService.vueInstance.axios.post(url, data, ApiService.mergeOptions(options, skipPrecheck));
  }

  static put(resource, data = {}, { options = {}, skipPrecheck = false } = {}) {
    let url = window.location.protocol + '//' + window.location.hostname + (window.location.port == '5173' ? ':6001' : (window.location.port !== '' ? ':' + window.location.port : '')) + resource;
    return ApiService.vueInstance.axios.put(url, data, ApiService.mergeOptions(options, skipPrecheck));
  }

  static patch(resource, data = {}, { options = {}, skipPrecheck = false } = {}) {
    let url = window.location.protocol + '//' + window.location.hostname + (window.location.port == '5173' ? ':6001' : (window.location.port !== '' ? ':' + window.location.port : '')) + resource;
    return ApiService.vueInstance.axios.patch(url, data, ApiService.mergeOptions(options, skipPrecheck));
  }

  // `params` is accepted here for the same reason get() accepts it: a caller
  // writing { params: ... } expects a query string, and silently dropping it
  // on a delete sends the request without the very field that says what to
  // delete.
  static delete(resource, { data, params = {}, options = {}, skipPrecheck = false } = {}) {
    let url = window.location.protocol + '//' + window.location.hostname + (window.location.port == '5173' ? ':6001' : (window.location.port !== '' ? ':' + window.location.port : '')) + resource;
    const config = ApiService.mergeOptions(options, skipPrecheck);
    // Merge rather than replace, so a caller that put params inside options
    // does not lose them.
    config.params = { ...(config.params || {}), ...params };
    if (data !== undefined) config.data = data;
    return ApiService.vueInstance.axios.delete(url, config);
  }

  static async getAuthSetup() {
    return await this.get('/api/v1/auth/setup', { skipPrecheck: true });
  }

  static async authMe() {
    return await this.get('/api/v1/auth/me', { skipPrecheck: true });
  }

  static async getMenus() {
    return await this.get('/api/v1/menus');
  }

  static async userInfo() {
    return await this.authMe();
  }

  static async getAllSavedCommands() {
    return await this.get('/api/v1/saved_commands');
  }

  static async getSavedCommandById(id) {
    return await this.get(`/api/v1/saved_commands/${id}`);
  }

  static async addSavedCommand(data) {
    return await this.post('/api/v1/saved_commands', data);
  }

  static async updateSavedCommand(id, data) {
    return await this.put(`/api/v1/saved_commands/${id}`, data);
  }

  static async deleteSavedCommand(id) {
    return await this.delete(`/api/v1/saved_commands/${id}`);
  }

  static async login(email, password) {
    const parameters = { email, password };
    return await this.post('/api/v1/user/sign/in', parameters, { skipPrecheck: true });
  }

  static async signUp(email, password) {
    return await this.post('/api/v1/user/sign/up', { email, password }, { skipPrecheck: true });
  }

  static async getUsers() {
    return await this.get('/api/v1/users');
  }

  static async createUser(data) {
    return await this.post('/api/v1/users', data);
  }

  static async updateUser(id, data) {
    return await this.put(`/api/v1/users/${id}`, data);
  }

  static async deleteUser(id) {
    return await this.delete(`/api/v1/users/${id}`);
  }

  static async getMenuOptions() {
    return await this.get('/api/v1/users/menu-options');
  }

  static async signOut() {
    return await this.post('/api/v1/user/sign/out', {})
  }

  static logout() {
    ApiService.clearJWT();
    // Tunnel token'ı Redock logout'ta silmiyoruz; kullanıcı tekrar giriş yapsa tunnel tarafı değişmez.
  }

  static async regenerateXDebugConfiguration() {
    return await this.post('/api/v1/docker/regenerate', {});
  }

  static async addXDebugConfiguration() {
    return await this.get('/api/v1/docker/add_xdebug');
  }

  static async removeXDebugConfiguration() {
    return await this.get('/api/v1/docker/remove_xdebug');
  }

  static async restartNginxHttpd() {
    return await this.get('/api/v1/docker/restart_nginx_httpd');
  }

  static async selfUpdate() {
    return await this.get('/api/v1/docker/self_update');
  }

  static async install() {
    return await this.get('/api/v1/docker/install');
  }

  static async updateDocker() {
    return await this.get('/api/v1/docker/update_docker');
  }

  static async updateDockerImages() {
    return await this.get('/api/v1/docker/update_docker_images');
  }

  static async getLocalIp() {
    return await this.get('/api/v1/docker/ip');
  }

  static async getAllServices() {
    return await this.get('/api/v1/docker/services');
  }

  static async getDockerServiceSettings() {
    return await this.get('/api/v1/docker/service_settings');
  }

  static async updateDockerServiceSettings(data) {
    return await this.post('/api/v1/docker/service_settings', data);
  }

  // --- Stacks orchestration (repository-based, docker-compose-free) ---
  static async getStacksCatalog() {
    return await this.get('/api/v1/stacks/catalog');
  }

  static async getStacksStatus() {
    return await this.get('/api/v1/stacks/status');
  }

  static async stacksUp(services) {
    return await this.post('/api/v1/stacks/up', { services });
  }

  static async stacksDown(service) {
    return await this.post('/api/v1/stacks/down', { service });
  }

  static async stacksRestart(service) {
    return await this.post('/api/v1/stacks/restart', { service });
  }

  static async getStacksRepositories() {
    return await this.get('/api/v1/stacks/repositories');
  }

  static async addStacksRepository(data) {
    return await this.post('/api/v1/stacks/repositories', data);
  }

  static async updateStacksRepository(name, data) {
    return await this.post('/api/v1/stacks/repositories/update', { name, ...data });
  }

  static async toggleStacksRepository(name, enabled) {
    return await this.post('/api/v1/stacks/repositories/toggle', { name, enabled });
  }

  static async removeStacksRepository(name) {
    return await this.post('/api/v1/stacks/repositories/remove', { name });
  }

  static async syncStacksRepositories() {
    return await this.post('/api/v1/stacks/repositories/sync', {});
  }

  static async uploadStacksRepository(name, compose, file) {
    const fd = new FormData();
    fd.append('name', name);
    fd.append('compose', compose || '');
    fd.append('file', file);
    return await ApiService.vueInstance.axios.post('/api/v1/stacks/repositories/upload', fd);
  }

  static async addStacksService(spec) {
    return await this.post('/api/v1/stacks/services', spec);
  }

  static async updateStacksService(name, spec) {
    return await this.post('/api/v1/stacks/services/update', { name, ...spec });
  }

  static async removeStacksService(name) {
    return await this.post('/api/v1/stacks/services/remove', { name });
  }

  static async getStacksEnv() {
    return await this.get('/api/v1/stacks/env');
  }

  static async saveStacksEnv(vars) {
    return await this.post('/api/v1/stacks/env', { vars });
  }

  static async getDevEnvSettings() {
    return await this.get('/api/v1/stacks/devenv/settings');
  }

  static async saveDevEnvSettings(settings) {
    return await this.post('/api/v1/stacks/devenv/settings', settings);
  }

  static async getAllVHosts() {
    return await this.get('/api/v1/docker/vhosts');
  }

  static async starVHost(path) {
    return await this.post('/api/v1/docker/star_vhost', { path: path });
  }

  static async unstarVHost(path) {
    return await this.post('/api/v1/docker/unstar_vhost', { path: path });
  }

  static async getVHostContent(path) {
    return await this.post('/api/v1/docker/get_vhost', { path: path });
  }

  static async setVHostContent(path, content) {
    return await this.post('/api/v1/docker/set_vhost', { path: path, content: content });
  }

  static async deleteVHost(path) {
    return await this.post('/api/v1/docker/delete_vhost', { path: path });
  }

  static async getVHostEnvMode(path) {
    return await this.post('/api/v1/docker/vhost_env_mode', { path: path });
  }

  static async toggleVHostEnvMode(path) {
    return await this.post('/api/v1/docker/toggle_vhost_env', { path: path });
  }

  static async getVHostTerminalInfo(path) {
    return await this.post('/api/v1/docker/vhost_terminal_info', { path: path });
  }

  static async getPhpServices() {
    return await this.get('/api/v1/docker/php_services');
  }

  static async addVHost(data) {
    return await this.post('/api/v1/docker/create_vhost', data);
  }

  static async getPersonalContainers(data) {
    return await this.get('/api/v1/docker/devenv', data);
  }

  static async addPersonalContainer(data) {
    return await this.post('/api/v1/docker/create_devenv', data);
  }

  static async editPersonalContainer(data) {
    return await this.post('/api/v1/docker/edit_devenv', data);
  }

  static async deletePersonalContainer(data) {
    return await this.post('/api/v1/docker/delete_devenv', data);
  }

  static async regeneratePersonalContainer() {
    return await this.get('/api/v1/docker/regenerate_devenv');
  }

  static async checkLogin() {
    return await this.get('/api/v1/tunnel/client/check-login');
  }

  static async tunnelLogin(email, password) {
    return await this.post('/api/v1/tunnel/auth/login', {
      email,
      password
    }, { skipPrecheck: true });
  }

  /** Harici tünel sunucusunda login (federation). skipPrecheck: JWT yoksa login'e yönlendirme. */
  static async tunnelLoginExternal(baseURL, email, password) {
    const base = (baseURL || '').replace(/\/$/, '');
    return await externalAxios.post(base + '/api/v1/tunnel/auth/login', { email, password }, {
      headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
      skipPrecheck: true,
    });
  }

  /** Harici tünel sunucusunda kayıt (federation). skipPrecheck: JWT yoksa login'e yönlendirme. */
  static async tunnelRegisterExternal(baseURL, email, password) {
    const base = (baseURL || '').replace(/\/$/, '');
    return await externalAxios.post(base + '/api/v1/tunnel/auth/register', { email, password }, {
      headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
      skipPrecheck: true,
    });
  }

  static async tunnelRegister(email, password) {
    return await this.post('/api/v1/tunnel/auth/register', {
      email,
      password
    }, { skipPrecheck: true });
  }

  static async tunnelLogout() {
    return await this.get('/api/v1/tunnel/client/logout');
  }

  static async tunnelList(serverId) {
    if (serverId) return this.get('/api/v1/tunnel/client/proxy/list', { params: { server_id: serverId } });
    return this.get('/api/v1/tunnel/domains');
  }

  static async tunnelDelete(data, serverId) {
    if (serverId) return this.post('/api/v1/tunnel/client/proxy/delete', { server_id: serverId, data });
    return this.delete(`/api/v1/tunnel/domains/${data?.id ?? data?.ID}`);
  }

  static async tunnelCreate(data, serverId) {
    if (serverId) return this.post('/api/v1/tunnel/client/proxy/add', { server_id: serverId, data });
    return this.post('/api/v1/tunnel/domains', { domain: data?.domain ?? data?.Domain, protocol: data?.protocol || 'http' });
  }

  // Tunnel server API (this redock as server): OAuth2 Bearer token
  static async getCloudflareZones(accountId = null) {
    const url = accountId
      ? `/api/cloudflare/accounts/${accountId}/zones`
      : '/api/cloudflare/zones';
    return await this.get(url);
  }

  static async tunnelServerGetConfig() {
    return await this.get('/api/v1/tunnel/server/config');
  }

  static async tunnelServerUpdateConfig(data) {
    return await this.patch('/api/v1/tunnel/server/config', data);
  }

  static async tunnelDomainsList(serverId) {
    if (serverId) return this.get('/api/v1/tunnel/client/proxy/domains', { params: { server_id: serverId } });
    return this.get('/api/v1/tunnel/domains');
  }

  static async tunnelDomainCreate(data, serverId) {
    const payload = { protocol: data?.protocol || 'all' };
    if (serverId) return this.post('/api/v1/tunnel/client/proxy/domains', { server_id: serverId, ...payload });
    return this.post('/api/v1/tunnel/domains', payload);
  }

  static async tunnelDomainDelete(id, serverId) {
    if (serverId) return this.delete(`/api/v1/tunnel/client/proxy/domains/${id}?server_id=${encodeURIComponent(serverId)}`);
    return this.delete(`/api/v1/tunnel/domains/${id}`);
  }

  static async tunnelServersList() {
    return await this.get('/api/v1/tunnel/client/servers');
  }

  static async tunnelServerCreate(data) {
    return await this.post('/api/v1/tunnel/client/servers', data);
  }

  static async tunnelServerUpdate(id, data) {
    return await this.patch(`/api/v1/tunnel/client/servers/${id}`, data);
  }

  static async tunnelServerDelete(id) {
    return await this.delete(`/api/v1/tunnel/client/servers/${id}`);
  }

  static async tunnelCredentialsList(baseUrl = '') {
    const url = baseUrl ? `/api/v1/tunnel/client/credentials?base_url=${encodeURIComponent(baseUrl)}` : '/api/v1/tunnel/client/credentials';
    return await this.get(url);
  }

  static async tunnelCredentialSave(data) {
    return await this.post('/api/v1/tunnel/client/credentials', data);
  }

  /** Backend callback URL alır; login sayfası token'ı bu URL'e yönlendirir, backend kaydedip proxy client'a redirect eder. */
  static async tunnelAuthPrepare(serverId, clientRedirect) {
    return await this.post('/api/v1/tunnel/client/auth/prepare', { server_id: serverId, client_redirect: clientRedirect });
  }

  // The server never opens a tunnel itself any more: starting one is always
  // this device connecting out to a tunnel server.
  static async tunnelStart(data, serverId) {
    return this.post('/api/v1/tunnel/client/proxy/start', { server_id: serverId, data });
  }

  static async tunnelStop(data, serverId) {
    return this.post('/api/v1/tunnel/client/proxy/stop', { server_id: serverId, data });
  }

  static async tunnelRenew(data, serverId) {
    if (serverId) return this.post('/api/v1/tunnel/client/proxy/renew', { server_id: serverId, data });
    return this.post('/api/v1/tunnel/renew', data);
  }



  // Remote agent management (server-side admin).
  // Tunnel users (server side, admin): registrations wait for approval.
  static async tunnelUsersList() {
    return this.get('/api/v1/tunnel/server/users');
  }

  static async tunnelUserApprove(id) {
    return this.post(`/api/v1/tunnel/server/users/${id}/approve`, {});
  }

  static async tunnelUserDisable(id) {
    return this.post(`/api/v1/tunnel/server/users/${id}/disable`, {});
  }

  static async tunnelUserDelete(id) {
    return this.delete(`/api/v1/tunnel/server/users/${id}`);
  }

  // One-time code an admin hands to a device so it can enroll as an agent.
  static async tunnelAgentEnrollmentCreate(label) {
    return this.post('/api/v1/tunnel/agents/enrollments', { label });
  }

  // This device as an agent of a tunnel server.
  static async tunnelLocalAgentStatus() {
    return this.get('/api/v1/tunnel/client/agent');
  }

  static async tunnelLocalAgentEnroll(data) {
    return this.post('/api/v1/tunnel/client/agent/enroll', data);
  }

  static async tunnelLocalAgentSetTargets(allowedTargets) {
    return this.put('/api/v1/tunnel/client/agent/allowed-targets', { allowed_targets: allowedTargets });
  }

  static async tunnelLocalAgentUnenroll() {
    return this.delete('/api/v1/tunnel/client/agent');
  }

  static async tunnelAgentsList() {
    return this.get('/api/v1/tunnel/agents');
  }

  static async tunnelAgentDelete(id) {
    return this.delete(`/api/v1/tunnel/agents/${id}`);
  }

  static async tunnelAgentAssignmentsList(agentId) {
    return this.get(`/api/v1/tunnel/agents/${agentId}/assignments`);
  }

  static async tunnelAgentAssignmentCreate(agentId, data) {
    return this.post(`/api/v1/tunnel/agents/${agentId}/assignments`, data);
  }

  static async tunnelAgentAssignmentUpdate(agentId, asgId, data) {
    return this.put(`/api/v1/tunnel/agents/${agentId}/assignments/${asgId}`, data);
  }

  static async tunnelAgentAssignmentDelete(agentId, asgId) {
    return this.delete(`/api/v1/tunnel/agents/${agentId}/assignments/${asgId}`);
  }

  static async localProxyCreate(data) {
    return await this.post('/api/v1/local_proxy/create', data);
  }

  static async localProxyList() {
    return await this.get('/api/v1/local_proxy/list');
  }

  static async localProxyStart(data) {
    return await this.post('/api/v1/local_proxy/start', data);
  }

  static async localProxyStop(data) {
    return await this.post('/api/v1/local_proxy/stop', data);
  }

  static async localProxyDelete(data) {
    return await this.post('/api/v1/local_proxy/delete', data);
  }

  static async localProxyStartAll() {
    return await this.get('/api/v1/local_proxy/start_all');
  }

  static async turnStatus() { return await this.get('/api/v1/turn/status'); }
  static async turnGetConfig() { return await this.get('/api/v1/turn/config'); }
  static async turnUpdateConfig(data) { return await this.post('/api/v1/turn/config', data); }
  static async turnStart() { return await this.post('/api/v1/turn/start', {}); }
  static async turnStop() { return await this.post('/api/v1/turn/stop', {}); }
  static async turnListApps() { return await this.get('/api/v1/turn/apps'); }
  static async turnCreateApp(data) { return await this.post('/api/v1/turn/apps', data); }
  static async turnUpdateApp(data) { return await this.post('/api/v1/turn/apps/update', data); }
  static async turnRotateSecret(name) { return await this.post('/api/v1/turn/apps/rotate', { name }); }
  static async turnDeleteApp(name) { return await this.post('/api/v1/turn/apps/delete', { name }); }
  static async turnIssueCredentials(app, user) { return await this.post('/api/v1/turn/credentials', { app, user }); }
  static async turnSessions() { return await this.get('/api/v1/turn/sessions'); }
  static async turnKillSession(id, blockIP) { return await this.post('/api/v1/turn/sessions/kill', { id, block_ip: blockIP }); }
  static async turnEvents() { return await this.get('/api/v1/turn/events'); }
  static async turnBlocked() { return await this.get('/api/v1/turn/blocked'); }
  static async turnUnblock(ip) { return await this.post('/api/v1/turn/blocked/unblock', { ip }); }

  static async rtcListRooms() { return await this.get('/api/v1/rtc/rooms'); }
  static async rtcSaveRoom(data) { return await this.post('/api/v1/rtc/rooms', data); }
  static async rtcDeleteRoom(name) { return await this.post('/api/v1/rtc/rooms/delete', { name }); }
  static async rtcInvite(data) { return await this.post('/api/v1/rtc/rooms/invite', data); }
  static async rtcParticipants(room) { return await this.get(`/api/v1/rtc/rooms/${encodeURIComponent(room)}/participants`); }
  static async rtcKick(data) { return await this.post('/api/v1/rtc/rooms/kick', data); }
  static async rtcEndSession(data) { return await this.post('/api/v1/rtc/rooms/end', data); }
  static async rtcLock(data) { return await this.post('/api/v1/rtc/rooms/lock', data); }
  static async rtcClearChat(data) { return await this.post('/api/v1/rtc/rooms/clearchat', data); }
  static async rtcModeratorJoin(data) { return await this.post('/api/v1/rtc/rooms/moderate', data); }
  static async rtcAudit(room, limit) { return await this.get(`/api/v1/rtc/audit?room=${encodeURIComponent(room || '')}&limit=${limit || 200}`); }
  static async rtcRecordings(room) { return await this.get(`/api/v1/rtc/recordings?room=${encodeURIComponent(room || '')}`); }
  static async rtcRecord(data) { return await this.post('/api/v1/rtc/rooms/record', data); }
  static async rtcRecordingLink(data) { return await this.post('/api/v1/rtc/recordings/link', data); }
  static async rtcDeleteRecording(data) { return await this.post('/api/v1/rtc/recordings/delete', data); }
  static async rtcListAPIKeys() { return await this.get('/api/v1/rtc/apikeys'); }
  static async rtcCreateAPIKey(name) { return await this.post('/api/v1/rtc/apikeys', { name }); }
  static async rtcDeleteAPIKey(id) { return await this.post('/api/v1/rtc/apikeys/delete', { id }); }

  static async rtcPorts() { return await this.get('/api/v1/rtc/ports'); }

  static async rtcStatus() {
    return await this.get('/api/v1/rtc/status');
  }

  static async rtcGetConfig() {
    return await this.get('/api/v1/rtc/config');
  }

  static async rtcUpdateConfig(data) {
    return await this.post('/api/v1/rtc/config', data);
  }

  static async rtcStart() {
    return await this.post('/api/v1/rtc/start', {});
  }

  static async rtcStop() {
    return await this.post('/api/v1/rtc/stop', {});
  }

  static async onionStatus() {
    return await this.get('/api/v1/onion/status');
  }

  static async onionList() {
    return await this.get('/api/v1/onion/list');
  }

  static async onionCreate(data) {
    return await this.post('/api/v1/onion/create', data);
  }

  static async onionUpdate(id, data) {
    return await this.put(`/api/v1/onion/${id}`, data);
  }

  static async onionDelete(id) {
    return await this.delete(`/api/v1/onion/${id}`);
  }

  static async addService(service) {
    return await this.post('/api/v1/docker/add_service', {
      service: service
    });
  }

  static async removeService(service) {
    return await this.post('/api/v1/docker/remove_service', {
      service: service
    });
  }

  static async getXDebugAdapterSettings() {
    return await this.get('/api/v1/php_xdebug_adapter/settings');
  }

  static async addXDebugAdapterSettings(data) {
    return await this.post('/api/v1/php_xdebug_adapter/add', data);
  }

  static async removeXDebugAdapterSettings(data) {
    return await this.post('/api/v1/php_xdebug_adapter/remove', data);
  }

  static async updateXDebugAdapterSettings(data) {
    return await this.post('/api/v1/php_xdebug_adapter/update', data);
  }

  static async stopXDebugAdapter() {
    return await this.get('/api/v1/php_xdebug_adapter/stop');
  }

  static async startXDebugAdapter() {
    return await this.get('/api/v1/php_xdebug_adapter/start');
  }

  // Deployment API methods
  static async deploymentList() {
    return await this.get('/api/v1/deployment/list');
  }

  static async deploymentAdd(data) {
    return await this.post('/api/v1/deployment/add', data);
  }

  static async deploymentUpdate(data) {
    return await this.post('/api/v1/deployment/update', data);
  }

  static async deploymentDelete(data) {
    return await this.post('/api/v1/deployment/delete', data);
  }

  static async deploymentSetCredentials(data) {
    return await this.post('/api/v1/deployment/set_credentials', data);
  }

  static async deploymentGetSettings() {
    return await this.get('/api/v1/deployment/settings');
  }

  // API Gateway methods
  static async apiGatewayGetConfig() {
    return await this.get('/api/v1/api_gateway/config');
  }

  static async apiGatewayUpdateConfig(data) {
    return await this.post('/api/v1/api_gateway/config', data);
  }

  static async apiGatewayStart() {
    return await this.post('/api/v1/api_gateway/start');
  }

  static async apiGatewayStop() {
    return await this.post('/api/v1/api_gateway/stop');
  }

  static async apiGatewayStatus() {
    return await this.get('/api/v1/api_gateway/status');
  }

  static async apiGatewayStats() {
    return await this.get('/api/v1/api_gateway/stats');
  }

  static async apiGatewayHealth() {
    return await this.get('/api/v1/api_gateway/health');
  }

  static async apiGatewayBlockClient(data) {
    return await this.post('/api/v1/api_gateway/clients/block', data);
  }

  static async apiGatewayUnblockClient(data) {
    return await this.post('/api/v1/api_gateway/clients/unblock', data);
  }

  static async apiGatewayProxyCandidates() {
    return await this.get('/api/v1/api_gateway/proxy_candidates');
  }

  static async apiGatewayListServices() {
    return await this.get('/api/v1/api_gateway/services');
  }

  static async apiGatewayAddService(data) {
    return await this.post('/api/v1/api_gateway/services', data);
  }

  static async apiGatewayUpdateService(data) {
    return await this.put('/api/v1/api_gateway/services', data);
  }

  static async apiGatewayDeleteService(data) {
    let url = window.location.protocol + '//' + window.location.hostname + (window.location.port == '5173' ? ':6001' : (window.location.port !== '' ? ':' + window.location.port : '')) + '/api/v1/api_gateway/services';
    return ApiService.vueInstance.axios.delete(url, { data });
  }

  static async apiGatewayListRoutes() {
    return await this.get('/api/v1/api_gateway/routes');
  }

  static async apiGatewayAddRoute(data) {
    return await this.post('/api/v1/api_gateway/routes', data);
  }

  static async apiGatewayUpdateRoute(data) {
    return await this.put('/api/v1/api_gateway/routes', data);
  }

  static async apiGatewayDeleteRoute(data) {
    let url = window.location.protocol + '//' + window.location.hostname + (window.location.port == '5173' ? ':6001' : (window.location.port !== '' ? ':' + window.location.port : '')) + '/api/v1/api_gateway/routes';
    return ApiService.vueInstance.axios.delete(url, { data });
  }

  static async apiGatewayListUpstreams() {
    return await this.get('/api/v1/api_gateway/upstreams');
  }

  static async apiGatewayAddUpstream(data) {
    return await this.post('/api/v1/api_gateway/upstreams', data);
  }

  static async apiGatewayUpdateUpstream(data) {
    return await this.put('/api/v1/api_gateway/upstreams', data);
  }

  static async apiGatewayDeleteUpstream(data) {
    let url = window.location.protocol + '//' + window.location.hostname + (window.location.port == '5173' ? ':6001' : (window.location.port !== '' ? ':' + window.location.port : '')) + '/api/v1/api_gateway/upstreams';
    return ApiService.vueInstance.axios.delete(url, { data });
  }

  static async apiGatewayTestUpstream(data) {
    return await this.post('/api/v1/api_gateway/test_upstream', data);
  }

  static async apiGatewayHealthCheck(data) {
    return await this.post('/api/v1/api_gateway/health_check', data);
  }

  static async apiGatewayValidate(data) {
    return await this.post('/api/v1/api_gateway/validate', data);
  }

  // Certificate/Let's Encrypt methods
  static async apiGatewayCertificateInfo() {
    return await this.get('/api/v1/api_gateway/certificate');
  }

  static async apiGatewayRequestCertificate() {
    return await this.post('/api/v1/api_gateway/certificate/request');
  }

  static async apiGatewayRenewerStatus() {
    return await this.get('/api/v1/api_gateway/certificate/renewer');
  }

  static async apiGatewayStartRenewer() {
    return await this.post('/api/v1/api_gateway/certificate/renewer/start');
  }

  static async apiGatewayStopRenewer() {
    return await this.post('/api/v1/api_gateway/certificate/renewer/stop');
  }

  static async apiGatewayGetObservabilityStatus() {
    return await this.get('/api/v1/api_gateway/observability');
  }

  static async apiGatewayConfigureObservability(data) {
    return await this.post('/api/v1/api_gateway/observability', data);
  }

  // Update methods
  static async getCurrentVersion() {
    return await this.get('/api/updates/version');
  }

  static async getAvailableUpdates() {
    return await this.get('/api/updates/available');
  }

  static async applyUpdate(version) {
    return await this.post('/api/updates/apply', { version });
  }

  // IP Alias (network interface alias management)
  static async getNetworkInterfaces() {
    return await this.get('/api/v1/network/interfaces');
  }

  static async getNetworkAddresses(interfaceName) {
    return await this.get('/api/v1/network/addresses', { params: { interface: interfaceName } });
  }

  static async addNetworkAlias(data) {
    return await this.post('/api/v1/network/alias/add', data);
  }

  static async removeNetworkAlias(data) {
    return await this.post('/api/v1/network/alias/remove', data);
  }

  static async getNetworkClientCommand() {
    return await this.get('/api/v1/network/client-command');
  }

  // Backups
  static async listBackups() {
    return await this.get('/api/v1/backups');
  }

  static async createBackup(reason) {
    return await this.post('/api/v1/backups', { reason: reason || 'manual' });
  }

  static async deleteBackup(id) {
    return await this.delete('/api/v1/backups', { data: { id } });
  }

  static async restoreBackup(id) {
    return await this.post('/api/v1/backups/restore', { id });
  }

  // Streams the backup as a Blob so the browser can save it. JWT goes
  // through the axios default headers; <a href="..."> would skip auth.
  static async downloadBackup(id) {
    return await this.get('/api/v1/backups/download', {
      params: { id },
      options: { responseType: 'blob' }
    });
  }

  static async uploadBackup(file) {
    const form = new FormData();
    form.append('file', file);
    return await this.post('/api/v1/backups/upload', form, {
      options: { headers: { 'Content-Type': 'multipart/form-data' } }
    });
  }

  static async getBackupConfig() {
    return await this.get('/api/v1/backups/config');
  }

  static async updateBackupConfig(data) {
    return await this.put('/api/v1/backups/config', data);
  }

  // Memory guard
  static async getMemoryStatus() {
    return await this.get('/api/v1/system/memory');
  }

  static async getMemoryHistory() {
    return await this.get('/api/v1/system/memory/history');
  }

  static async getMemoryEvents() {
    return await this.get('/api/v1/system/memory/events');
  }

  static async updateMemoryConfig(data) {
    return await this.put('/api/v1/system/memory/config', data);
  }

  static async releaseMemory(level) {
    return await this.post('/api/v1/system/memory/release', { level: level || 'critical' });
  }

}

export default ApiService;
