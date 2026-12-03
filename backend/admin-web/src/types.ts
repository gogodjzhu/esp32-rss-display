// 与后端 /admin/status、/admin/feeds/{id}/items、/admin/feeds/preview 的响应保持一致。
// 后端是唯一数据源，这里只做类型声明。

/** 采集任务状态；未知值按原样展示，避免新增状态时前端报错。 */
export type FeedFetchState =
  | 'waiting_proxy'
  | 'queued'
  | 'collecting'
  | 'running'
  | 'failed'
  | 'completed'
  | 'disabled'
  | (string & {});

export interface ProxyStatus {
  id: string;
  online: boolean;
  capacity: number;
  running: number;
  last_seen: string;
}

export interface FeedStatus {
  id: number;
  name: string;
  url: string;
  enabled: boolean;
  /** 是否按全局兴趣偏好为该源条目评分并过滤；默认关闭。 */
  interest_filter_enabled: boolean;
  cover_image_path: string;
  items_today: number;
  items_total: number;
  shown_total: number;
  nfc_opens: number;
  rating_count: number;
  rating_avg: number;
  last_success_at: string | null;
  last_error_at: string | null;
  last_error?: string;
  last_new_item_at: string | null;
  fetch_state: FeedFetchState;
  last_proxy_id: string;
  next_fetch_at: string | null;
  image_failures: number;
}

export interface DailyCount {
  date: string;
  count: number;
}

export interface RatingStats {
  count: number;
  avg: number;
  dist: number[];
}

export interface BuildInfo {
  version: string;
  revision: string;
}

export interface AdminStatus {
  build?: BuildInfo;
  time: string;
  max_age_hours: number;
  fetch_interval_minutes: number;
  last_fetch_at: string | null;
  feeds: FeedStatus[];
  items: { total: number; last_24h: number };
  devices: { total: number; active_1h: number };
  images: { files: number; bytes: number };
  database: { file?: string; bytes: number };
  ratings: RatingStats;
  items_by_day: DailyCount[];
  proxies: ProxyStatus[];
}

/** 条目兴趣评分状态；未知值按原样处理，避免新增状态时前端报错。 */
export type InterestItemState =
  | 'pending'
  | 'processing'
  | 'succeeded'
  | 'failed'
  | ''
  | (string & {});

export interface AdminItem {
  id: number;
  title: string;
  /** 显示译文时返回原标题，供悬浮对照。 */
  original_title?: string;
  url: string;
  image_url: string;
  published_at: string | null;
  created_at: string;
  show_count: number;
  nfc_opens: number;
  rating_count: number;
  rating_avg: number;
  /** 兴趣评分（0..5，小数）；未评分时为 null。 */
  interest_score: number | null;
  interest_status: InterestItemState;
  /** 偏好变更、显式重评或任务未成功时，旧评分会被标记为过期。 */
  interest_stale: boolean;
  interest_confidence: number | null;
  interest_scored_at: string | null;
  interest_model: string;
  interest_error: string;
}

export interface AdminItemList {
  items: AdminItem[];
  total: number;
  has_more: boolean;
}

export interface PreviewItem {
  title: string;
  url: string;
  published_at: string | null;
}

export interface FeedPreview {
  url: string;
  title: string;
  description: string;
  items: PreviewItem[];
  item_count: number;
}

export interface FeedInput {
  name: string;
  url: string;
  enabled: boolean;
  interest_filter_enabled: boolean;
}

/** POST /admin/feeds/{id}/refresh 的成功响应。 */
export interface RefreshResult {
  status: string;
}

/** 与后端 /admin/config 的响应保持一致。 */
export interface AdminConfig {
  /** 英文标题翻译开关；开启后后台排队翻译，关闭时设备端一律使用原标题。 */
  translation_enabled: boolean;
  /** 兴趣偏好的自然语言描述，用于生成条目兴趣评分。 */
  interest_preferences: string;
  /** 兴趣评分阈值（0..5，步长 0.1），低于阈值的条目在设备端过滤。 */
  interest_threshold: number;
}

/**
 * PUT /admin/config 只提交明确修改的字段。
 * 后端按提供字段更新，避免翻译开关与兴趣配置互相覆盖。
 */
export type AdminConfigUpdate = Partial<
  Pick<AdminConfig, 'translation_enabled' | 'interest_preferences' | 'interest_threshold'>
>;

/** /admin/interest/status 以及 retry/rescore 成功后返回的兴趣过滤服务状态。 */
export interface InterestStatus {
  configured: boolean;
  model: string;
  paused: boolean;
  last_success_at: string | null;
  last_error: string;
  pending: number;
  processing: number;
  succeeded: number;
  failed: number;
}

/**
 * /admin/translation/status 以及 retry 成功后返回的标题翻译服务状态。
 * 计数仅针对保留期内条目，pending/processing/failed 互斥；
 * succeeded 只统计真实译文，skipped 表示无需翻译且已缓存原文。
 */
export interface TranslationStatus {
  enabled: boolean;
  running: boolean;
  cooling_down: boolean;
  pending: number;
  processing: number;
  succeeded: number;
  skipped: number;
  failed: number;
  last_success_at: string | null;
  last_error: string;
  next_retry_at: string | null;
}
