import { useCallback, useEffect, useRef, useState } from 'react';
import {
  Avatar,
  Button,
  Drawer,
  Empty,
  Grid,
  Input,
  List,
  Space,
  Spin,
  Switch,
  Tooltip,
  Typography,
  theme as antdTheme,
} from 'antd';
import { LinkOutlined, PictureOutlined, SearchOutlined, TranslationOutlined } from '@ant-design/icons';
import { api } from '../api';
import { fromNow, formatTime } from '../format';
import type { AdminItem, FeedStatus } from '../types';

const { Text, Link } = Typography;
const PAGE_SIZE = 30;

interface Props {
  feed: FeedStatus | null;
  open: boolean;
  onClose: () => void;
}

/** 评分详情放在 Tooltip，列表里只展示分数与过期标记。 */
function interestDetail(item: AdminItem): string {
  const parts: string[] = [];
  if (typeof item.interest_score === 'number') parts.push(`分数 ${item.interest_score.toFixed(2)}`);
  if (typeof item.interest_confidence === 'number') {
    parts.push(`置信度 ${item.interest_confidence.toFixed(2)}`);
  }
  if (item.interest_model) parts.push(`模型 ${item.interest_model}`);
  if (item.interest_scored_at) parts.push(`评分时间 ${formatTime(item.interest_scored_at)}`);
  if (item.interest_stale) parts.push('评分已过期，可重新评分');
  if (item.interest_error) parts.push(`错误 ${item.interest_error}`);
  return parts.join(' · ') || '暂无评分详情';
}

/** 关闭过滤时显示「未开启」；开启时按状态展示进度、分数或失败原因。 */
function InterestLine({ item, enabled }: { item: AdminItem; enabled: boolean }) {
  if (!enabled) return <Text type="secondary">兴趣过滤未开启</Text>;

  const status = (item.interest_status || '').toLowerCase();
  if (status === 'pending') return <Text type="secondary">兴趣评分排队中</Text>;
  if (status === 'processing') return <Text type="secondary">兴趣评分中</Text>;
  if (status === 'failed') {
    return (
      <Tooltip title={item.interest_error || '兴趣评分失败'}>
        <Text type="danger">兴趣评分失败</Text>
      </Tooltip>
    );
  }

  if (typeof item.interest_score === 'number') {
    return (
      <Tooltip title={interestDetail(item)}>
        <span>
          兴趣 <Text strong>{item.interest_score.toFixed(2)}</Text>
          {item.interest_stale && <Text type="warning"> · 过期</Text>}
        </span>
      </Tooltip>
    );
  }

  return <Text type="secondary">未评分</Text>;
}

/** 单个订阅源的条目抽屉：标题 + 原文跳转 + 互动数据，移动端全屏。 */
export function FeedItemsDrawer({ feed, open, onClose }: Props) {
  const { token } = antdTheme.useToken();
  const screens = Grid.useBreakpoint();

  const [items, setItems] = useState<AdminItem[]>([]);
  const [total, setTotal] = useState(0);
  const [hasMore, setHasMore] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [search, setSearch] = useState('');
  const [query, setQuery] = useState('');
  const [hideFiltered, setHideFiltered] = useState(true);
  const requestRef = useRef<AbortController | null>(null);
  const feedID = feed?.id;
  const filterEnabled = Boolean(feed?.interest_filter_enabled);
  const filtering = hideFiltered && filterEnabled;

  useEffect(() => {
    const timer = window.setTimeout(() => setQuery(search.trim()), 300);
    return () => window.clearTimeout(timer);
  }, [search]);

  const load = useCallback(
    async (offset: number) => {
      if (!open || feedID === undefined) return;
      // 切换源、搜索或过滤条件时取消旧请求，避免晚到的响应覆盖新列表。
      requestRef.current?.abort();
      const controller = new AbortController();
      requestRef.current = controller;
      setLoading(true);
      setError('');
      try {
        const page = await api.feedItems(feedID, offset, PAGE_SIZE, {
          query,
          hideFiltered: filtering,
          signal: controller.signal,
        });
        if (controller.signal.aborted) return;
        setItems((prev) => (offset === 0 ? page.items : [...prev, ...page.items]));
        setTotal(page.total);
        setHasMore(page.has_more);
      } catch (err) {
        if (!controller.signal.aborted) {
          setError(err instanceof Error ? err.message : String(err));
        }
      } finally {
        if (!controller.signal.aborted) setLoading(false);
      }
    },
    [open, feedID, query, filtering],
  );

  useEffect(() => {
    setItems([]);
    setTotal(0);
    setHasMore(false);
    void load(0);
    return () => requestRef.current?.abort();
  }, [load]);

  return (
    <Drawer
      open={open}
      onClose={onClose}
      width={screens.md ? 720 : '100%'}
      title={
        <Space direction="vertical" size={0}>
          <Text strong>{feed?.name ?? ''}</Text>
          <Text type="secondary" style={{ fontSize: 12, fontWeight: 'normal' }}>
            {query || filtering ? '符合条件' : '共'} {total} 条 · 最近新增 {fromNow(feed?.last_new_item_at)}
          </Text>
        </Space>
      }
      extra={
        feed && (
          <Tooltip title="打开订阅源原文">
            <Button type="text" icon={<LinkOutlined />} href={feed.url} target="_blank" />
          </Tooltip>
        )
      }
    >
      <Space direction="vertical" size={12} style={{ width: '100%', marginBottom: 16 }}>
        <Input
          allowClear
          prefix={<SearchOutlined />}
          placeholder="搜索标题（支持原文和译文）"
          aria-label="搜索条目标题"
          value={search}
          onChange={(event) => setSearch(event.target.value)}
        />
        <Space size={8} wrap>
          <Switch
            size="small"
            checked={filtering}
            disabled={!filterEnabled}
            onChange={setHideFiltered}
            aria-label="隐藏被过滤条目"
          />
          <Tooltip
            title={filterEnabled
              ? '仅显示当前兴趣评分达到阈值的条目；待评分、失败和过期评分也会隐藏'
              : '该订阅源尚未开启兴趣过滤'}
          >
            <Text type="secondary">隐藏被过滤条目</Text>
          </Tooltip>
        </Space>
      </Space>

      {error && (
        <Empty
          description={error}
          image={Empty.PRESENTED_IMAGE_SIMPLE}
          style={{ marginTop: 48 }}
        />
      )}

      {!error && !loading && items.length === 0 && (
        <Empty
          description={query || filtering ? '没有符合条件的条目，可调整搜索或关闭隐藏开关' : '该源还没有抓取到条目'}
          style={{ marginTop: 48 }}
        />
      )}

      <List
        itemLayout="horizontal"
        dataSource={items}
        renderItem={(item) => (
          <List.Item
            key={item.id}
            style={{ paddingInline: 0 }}
            actions={[
              <Tooltip key="open" title="跳转原文">
                <Button
                  type="text"
                  size="small"
                  icon={<LinkOutlined />}
                  href={item.url}
                  target="_blank"
                />
              </Tooltip>,
            ]}
          >
            <List.Item.Meta
              avatar={
                <Avatar
                  shape="square"
                  size={56}
                  src={item.image_url}
                  icon={<PictureOutlined />}
                  style={{ border: `1px solid ${token.colorBorderSecondary}` }}
                />
              }
              title={
                <div style={{ display: 'flex', alignItems: 'center', gap: 4, minWidth: 0 }}>
                  <Link href={item.url} target="_blank" ellipsis style={{ minWidth: 0 }}>
                    {item.title || '（无标题）'}
                  </Link>
                  {item.original_title && (
                    <Tooltip title={`原文：${item.original_title}`}>
                      <Button
                        type="text"
                        size="small"
                        icon={<TranslationOutlined />}
                        aria-label="查看原标题"
                        style={{ flexShrink: 0, color: token.colorTextSecondary }}
                      />
                    </Tooltip>
                  )}
                </div>
              }
              description={
                <Space size={12} wrap style={{ fontSize: 12 }}>
                  <Tooltip title={formatTime(item.published_at || item.created_at)}>
                    <span>{fromNow(item.published_at || item.created_at)}</span>
                  </Tooltip>
                  <span>展示 {item.show_count}</span>
                  <span>NFC {item.nfc_opens}</span>
                  {item.rating_count > 0 && (
                    <span>
                      ★ {item.rating_avg.toFixed(1)}（{item.rating_count}）
                    </span>
                  )}
                  <InterestLine item={item} enabled={Boolean(feed?.interest_filter_enabled)} />
                </Space>
              }
            />
          </List.Item>
        )}
      />

      <div style={{ textAlign: 'center', marginTop: 16 }}>
        {loading && <Spin />}
        {!loading && hasMore && (
          <Button onClick={() => void load(items.length)}>加载更多（剩余 {total - items.length}）</Button>
        )}
        {!loading && !hasMore && items.length > 0 && <Text type="secondary">已全部加载</Text>}
      </div>
    </Drawer>
  );
}
