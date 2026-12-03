import type {
  AdminConfig,
  AdminConfigUpdate,
  AdminItemList,
  AdminStatus,
  FeedInput,
  FeedPreview,
  FeedStatus,
  InterestStatus,
  RefreshResult,
  TranslationStatus,
} from './types';

/** 带 HTTP 状态码的接口错误，便于页面区分 503（无代理）与 504（超时）。 */
export class ApiError extends Error {
  readonly status: number;

  constructor(message: string, status: number) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
  }
}

// 后端错误统一返回 {error}，这里还原成可直接展示的文案。
async function parse<T>(res: Response): Promise<T> {
  if (res.status === 204) return null as T;
  const text = await res.text();
  let data: unknown = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = null;
    }
  }
  if (!res.ok) {
    const message =
      data && typeof data === 'object' && 'error' in data
        ? String((data as { error: unknown }).error)
        : `请求失败（HTTP ${res.status}）`;
    throw new ApiError(message, res.status);
  }
  return data as T;
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  return parse<T>(await fetch(path, init));
}

function jsonRequest<T>(path: string, method: string, body: unknown): Promise<T> {
  return request<T>(path, {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
}

export const api = {
  status: () => request<AdminStatus>('/admin/status'),

  preview: (url: string) => jsonRequest<FeedPreview>('/admin/feeds/preview', 'POST', { url }),

  feedItems: (
    id: number,
    offset = 0,
    limit = 30,
    options: { query?: string; hideFiltered?: boolean; signal?: AbortSignal } = {},
  ) => {
    const params = new URLSearchParams({ offset: String(offset), limit: String(limit) });
    if (options.query) params.set('q', options.query);
    if (options.hideFiltered) params.set('hide_filtered', 'true');
    return request<AdminItemList>(`/admin/feeds/${id}/items?${params}`, { signal: options.signal });
  },

  getConfig: () => request<AdminConfig>('/admin/config'),

  /** 只提交明确修改的字段，后端按字段更新。 */
  updateConfig: (input: AdminConfigUpdate) =>
    jsonRequest<AdminConfig>('/admin/config', 'PUT', input),

  /** 兴趣过滤服务状态：是否配置、模型、暂停与各阶段队列计数。 */
  interestStatus: () => request<InterestStatus>('/admin/interest/status'),

  /** 恢复暂停并重试失败条目；无请求体。 */
  interestRetry: () =>
    request<InterestStatus>('/admin/interest/retry', { method: 'POST' }),

  /** 重评所有开启过滤源的保留期内条目；无请求体。 */
  interestRescore: () =>
    request<InterestStatus>('/admin/interest/rescore', { method: 'POST' }),

  /** 标题翻译服务状态：开关、运行/冷却以及保留期内条目的翻译计数。 */
  translationStatus: () => request<TranslationStatus>('/admin/translation/status'),

  /** 手动触发失败条目重试；无请求体。 */
  translationRetry: () =>
    request<TranslationStatus>('/admin/translation/retry', { method: 'POST' }),

  createFeed: (input: FeedInput) => jsonRequest<FeedStatus>('/v1/feeds', 'POST', input),

  updateFeed: (id: number, patch: Partial<FeedInput>) =>
    jsonRequest<FeedStatus>(`/v1/feeds/${id}`, 'PATCH', patch),

  deleteFeed: (id: number) => request<void>(`/v1/feeds/${id}`, { method: 'DELETE' }),

  /** 手动触发一次采集；后端返回 202，任务由采集代理执行。 */
  refreshFeed: (id: number) =>
    request<RefreshResult>(`/admin/feeds/${id}/refresh`, { method: 'POST' }),

  uploadCover: async (id: number, file: File) => {
    const form = new FormData();
    form.append('image', file);
    return request<FeedStatus>(`/v1/feeds/${id}/cover`, { method: 'POST', body: form });
  },

  clearCover: (id: number) =>
    request<FeedStatus>(`/v1/feeds/${id}/cover`, { method: 'DELETE' }),
};
