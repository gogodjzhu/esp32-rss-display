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

export interface AdminItem {
  id: number;
  title: string;
  url: string;
  image_url: string;
  published_at: string | null;
  created_at: string;
  show_count: number;
  nfc_opens: number;
  rating_count: number;
  rating_avg: number;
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
}

/** POST /admin/feeds/{id}/refresh 的成功响应。 */
export interface RefreshResult {
  status: string;
}

/** 与后端 /admin/config 的响应保持一致。 */
export interface AdminConfig {
  /** 英文标题翻译开关；开启后后台排队翻译，关闭时设备端一律使用原标题。 */
  translation_enabled: boolean;
}
