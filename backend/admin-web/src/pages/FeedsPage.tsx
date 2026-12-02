import { useMemo, useState } from 'react';
import {
  App,
  Avatar,
  Badge,
  Button,
  Card,
  Dropdown,
  Grid,
  Input,
  Space,
  Switch,
  Table,
  Tooltip,
  Typography,
} from 'antd';
import type { MenuProps } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import {
  CheckCircleOutlined,
  DeleteOutlined,
  EditOutlined,
  MoreOutlined,
  PictureOutlined,
  PlusOutlined,
  ReloadOutlined,
  StopOutlined,
  SyncOutlined,
  UndoOutlined,
} from '@ant-design/icons';
import { api } from '../api';
import { coverURL, fromNow, formatTime, hostOf, isLater } from '../format';
import type { FeedStatus, ProxyStatus } from '../types';
import { FeedFormModal } from '../components/FeedFormModal';
import { FeedItemsDrawer } from '../components/FeedItemsDrawer';

const { Text } = Typography;

interface Props {
  feeds: FeedStatus[];
  proxies: ProxyStatus[];
  loading: boolean;
  onChanged: () => void;
}

type Health = {
  status: 'success' | 'error' | 'default' | 'processing' | 'warning';
  text: string;
};

function healthOf(feed: FeedStatus): Health {
  if (!feed.enabled) return { status: 'default', text: '停用' };
  if (feed.last_error_at && isLater(feed.last_error_at, feed.last_success_at)) {
    return { status: 'error', text: '异常' };
  }
  if (feed.last_success_at) return { status: 'success', text: '正常' };
  return { status: 'processing', text: '待抓取' };
}

/** 采集任务状态由后端快照给出；未知状态原样展示，避免新增状态时前端空白。 */
function fetchStateOf(state: string | undefined): Health {
  switch ((state ?? '').toLowerCase()) {
    case 'waiting_proxy':
      return { status: 'default', text: '等待代理' };
    case 'queued':
      return { status: 'warning', text: '排队' };
    case 'collecting':
    case 'running':
      return { status: 'processing', text: '采集中' };
    case 'failed':
      return { status: 'error', text: '失败' };
    case 'completed':
      return { status: 'success', text: '已完成' };
    case 'disabled':
      return { status: 'default', text: '停用' };
    default:
      return { status: 'default', text: state || '等待代理' };
  }
}

// 采集代理在线列表：普通表格，不引入新的仪表图。
const proxyColumns: ColumnsType<ProxyStatus> = [
  {
    title: '代理 ID',
    dataIndex: 'id',
    key: 'id',
    render: (id: string, proxy) => (
      <Space size={6}>
        <Badge status={proxy.online ? 'success' : 'default'} />
        <Text code>{id}</Text>
      </Space>
    ),
  },
  {
    title: '容量',
    dataIndex: 'capacity',
    key: 'capacity',
    width: 100,
    align: 'right',
  },
  {
    title: '运行任务',
    key: 'running',
    width: 120,
    align: 'right',
    render: (_, proxy) => (
      <span>
        <Text strong>{proxy.running}</Text>
        <Text type="secondary"> / {proxy.capacity}</Text>
      </span>
    ),
  },
  {
    title: '心跳',
    dataIndex: 'last_seen',
    key: 'last_seen',
    width: 150,
    render: (value: string) => value && !value.startsWith('0001-') ? (
      <Tooltip title={formatTime(value)}>
        <Text type="secondary">{fromNow(value)}</Text>
      </Tooltip>
    ) : <Text type="secondary">尚未连接</Text>,
  },
];

export function FeedsPage({ feeds, proxies, loading, onChanged }: Props) {
  const { message, modal } = App.useApp();
  const screens = Grid.useBreakpoint();
  // 窄屏收窄名称列，让「条目」也能挤进首屏可视区域
  const narrow = !screens.md;
  const [keyword, setKeyword] = useState('');
  const [editing, setEditing] = useState<FeedStatus | null>(null);
  const [formOpen, setFormOpen] = useState(false);
  const [active, setActive] = useState<FeedStatus | null>(null);
  const [drawerOpen, setDrawerOpen] = useState(false);

  const filtered = useMemo(() => {
    const q = keyword.trim().toLowerCase();
    if (!q) return feeds;
    return feeds.filter(
      (f) => f.name.toLowerCase().includes(q) || f.url.toLowerCase().includes(q),
    );
  }, [feeds, keyword]);

  function openCreate() {
    setEditing(null);
    setFormOpen(true);
  }

  function openEdit(feed: FeedStatus) {
    setEditing(feed);
    setFormOpen(true);
  }

  function openItems(feed: FeedStatus) {
    setActive(feed);
    setDrawerOpen(true);
  }

  async function toggle(feed: FeedStatus) {
    try {
      await api.updateFeed(feed.id, { enabled: !feed.enabled });
      message.success(feed.enabled ? '已停用' : '已启用');
      onChanged();
    } catch (err) {
      message.error(err instanceof Error ? err.message : String(err));
    }
  }

  // 列表里直接切换该源的兴趣过滤，无需进入编辑弹窗。
  async function toggleInterest(feed: FeedStatus) {
    try {
      await api.updateFeed(feed.id, {
        interest_filter_enabled: !feed.interest_filter_enabled,
      });
      message.success(feed.interest_filter_enabled ? '已关闭兴趣过滤' : '已开启兴趣过滤');
      onChanged();
    } catch (err) {
      message.error(err instanceof Error ? err.message : String(err));
    }
  }

  async function refreshFeed(feed: FeedStatus) {
    try {
      await api.refreshFeed(feed.id);
      message.success('已排队刷新，等待采集代理执行');
      onChanged();
    } catch (err) {
      message.error(err instanceof Error ? err.message : String(err));
    }
  }

  async function clearCover(feed: FeedStatus) {
    try {
      await api.clearCover(feed.id);
      message.success('已恢复按名称生成的默认封面');
      onChanged();
    } catch (err) {
      message.error(err instanceof Error ? err.message : String(err));
    }
  }

  function confirmDelete(feed: FeedStatus) {
    modal.confirm({
      title: `删除「${feed.name}」？`,
      content: '该源下已抓取的条目、评分与曝光记录会一并删除，无法恢复。',
      okText: '删除',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.deleteFeed(feed.id);
          message.success('已删除');
          onChanged();
        } catch (err) {
          // 抛出让 antd 保持弹窗打开，用户可以重试
          message.error(err instanceof Error ? err.message : String(err));
          throw err;
        }
      },
    });
  }

  const columns: ColumnsType<FeedStatus> = [
    {
      title: '订阅源',
      dataIndex: 'name',
      key: 'name',
      fixed: 'left',
      width: narrow ? 132 : 230,
      render: (_, feed) => (
        <Space size={10} style={{ width: '100%' }} align="center">
          <Avatar
            shape="square"
            size={narrow ? 30 : 38}
            src={coverURL(feed)}
            icon={<PictureOutlined />}
            style={{ flex: 'none' }}
          />
          <div style={{ minWidth: 0 }}>
            <Text strong ellipsis style={{ display: 'block', maxWidth: narrow ? 84 : 168 }}>
              {feed.name}
            </Text>
            <Tooltip title={feed.url}>
              <Text
                type="secondary"
                ellipsis
                style={{ fontSize: 12, display: 'block', maxWidth: narrow ? 84 : 168 }}
              >
                {hostOf(feed.url)}
              </Text>
            </Tooltip>
          </div>
        </Space>
      ),
    },
    {
      title: '健康',
      key: 'health',
      width: narrow ? 68 : 82,
      render: (_, feed) => {
        const health = healthOf(feed);
        return <Badge status={health.status} text={health.text} />;
      },
    },
    {
      title: '兴趣过滤',
      key: 'interest_filter',
      width: 96,
      align: 'center',
      render: (_, feed) => (
        // 阻止冒泡，避免点开关时同时打开条目抽屉
        <div onClick={(event) => event.stopPropagation()}>
          <Tooltip title={feed.interest_filter_enabled ? '关闭该源的兴趣过滤' : '开启该源的兴趣过滤'}>
            <Switch
              size="small"
              checked={feed.interest_filter_enabled}
              onChange={() => void toggleInterest(feed)}
              aria-label="兴趣过滤开关"
            />
          </Tooltip>
        </div>
      ),
    },
    {
      title: '采集状态',
      key: 'fetch_state',
      width: 96,
      render: (_, feed) => {
        const state = fetchStateOf(feed.fetch_state);
        return <Badge status={state.status} text={state.text} />;
      },
    },
    {
      title: '执行节点',
      key: 'last_proxy',
      width: 118,
      responsive: ['lg'],
      render: (_, feed) =>
        feed.last_proxy_id ? (
          <Tooltip title={`最近执行代理：${feed.last_proxy_id}`}>
            <Text code style={{ fontSize: 12 }}>
              {feed.last_proxy_id}
            </Text>
          </Tooltip>
        ) : (
          <Text type="secondary">—</Text>
        ),
    },
    {
      title: '下次刷新',
      key: 'next_fetch',
      width: 104,
      responsive: ['lg'],
      render: (_, feed) => (
        <Tooltip title={formatTime(feed.next_fetch_at)}>
          <Text type="secondary">{fromNow(feed.next_fetch_at)}</Text>
        </Tooltip>
      ),
    },
    {
      title: '图片失败',
      key: 'image_failures',
      width: 88,
      align: 'right',
      responsive: ['xl'],
      render: (_, feed) =>
        feed.image_failures > 0 ? (
          <Tooltip title={`最近一轮有 ${feed.image_failures} 张图片采集失败`}>
            <Text type="danger">{feed.image_failures}</Text>
          </Tooltip>
        ) : (
          <Text type="secondary">0</Text>
        ),
    },
    {
      title: '最近成功',
      key: 'last_success',
      width: 104,
      responsive: ['md'],
      render: (_, feed) => (
        <Tooltip title={formatTime(feed.last_success_at)}>
          <Text type="secondary">{fromNow(feed.last_success_at)}</Text>
        </Tooltip>
      ),
    },
    {
      title: '最近新内容',
      key: 'last_new',
      width: 108,
      responsive: ['lg'],
      render: (_, feed) => (
        <Tooltip title={formatTime(feed.last_new_item_at)}>
          <Text type="secondary">{fromNow(feed.last_new_item_at)}</Text>
        </Tooltip>
      ),
    },
    {
      title: '条目',
      key: 'items',
      width: 104,
      align: 'right',
      render: (_, feed) => (
        <Tooltip title={`今日新增 ${feed.items_today} 条 / 共 ${feed.items_total} 条`}>
          <span>
            <Text strong>{feed.items_total}</Text>
            <Text type="secondary" style={{ fontSize: 12 }}>
              {' '}
              · {feed.items_today}
            </Text>
          </span>
        </Tooltip>
      ),
    },
    {
      title: '互动',
      key: 'engagement',
      width: 168,
      responsive: ['xl'],
      render: (_, feed) => (
        <Tooltip title={`展示 ${feed.shown_total} 次 · NFC 打开 ${feed.nfc_opens} 次 · 平均评分 ${feed.rating_count ? feed.rating_avg.toFixed(2) : '无'}`}>
          <Text type="secondary" style={{ fontSize: 12, whiteSpace: 'nowrap' }}>
            展示 <Text>{feed.shown_total}</Text> · NFC <Text>{feed.nfc_opens}</Text> · ★{' '}
            <Text>{feed.rating_count ? feed.rating_avg.toFixed(1) : '—'}</Text>
          </Text>
        </Tooltip>
      ),
    },
    {
      title: '最近错误',
      key: 'error',
      // 不设宽度：作为弹性列吃掉表格剩余空间，避免右侧留白
      responsive: ['lg'],
      render: (_, feed) =>
        feed.last_error ? (
          <Tooltip title={feed.last_error}>
            <Text type="danger" ellipsis style={{ maxWidth: 140, fontSize: 12 }}>
              {feed.last_error}
            </Text>
          </Tooltip>
        ) : (
          <Text type="secondary">—</Text>
        ),
    },
    {
      title: '',
      key: 'actions',
      width: 52,
      align: 'right',
      fixed: 'right',
      render: (_, feed) => {
        const items: MenuProps['items'] = [
          { key: 'refresh', icon: <SyncOutlined />, label: '立即刷新', disabled: !feed.enabled },
          { key: 'edit', icon: <EditOutlined />, label: '编辑' },
          {
            key: 'toggle',
            icon: feed.enabled ? <StopOutlined /> : <CheckCircleOutlined />,
            label: feed.enabled ? '停用' : '启用',
          },
          {
            key: 'items',
            icon: <PictureOutlined />,
            label: '查看内容',
          },
          ...(feed.cover_image_path
            ? [{ key: 'cover-clear', icon: <UndoOutlined />, label: '恢复默认封面' }]
            : []),
          { type: 'divider' as const },
          { key: 'delete', icon: <DeleteOutlined />, label: '删除', danger: true },
        ];

        return (
          <div onClick={(event) => event.stopPropagation()}>
            <Dropdown
              trigger={['click']}
              menu={{
                items,
                onClick: ({ key }) => {
                  if (key === 'refresh') void refreshFeed(feed);
                  if (key === 'edit') openEdit(feed);
                  if (key === 'toggle') void toggle(feed);
                  if (key === 'items') openItems(feed);
                  if (key === 'cover-clear') void clearCover(feed);
                  if (key === 'delete') confirmDelete(feed);
                },
              }}
            >
              <Button type="text" icon={<MoreOutlined />} aria-label="操作" />
            </Dropdown>
          </div>
        );
      },
    },
  ];

  const enabledCount = feeds.filter((f) => f.enabled).length;
  const onlineCount = proxies.filter((p) => p.online).length;

  return (
    <Space direction="vertical" size={12} style={{ width: '100%' }}>
      <Card
        size="small"
        title="采集代理"
        extra={
          <Text type="secondary" style={{ fontSize: 12 }}>
            {onlineCount} 在线 / 共 {proxies.length} 个
          </Text>
        }
      >
        <Table<ProxyStatus>
          rowKey="id"
          size="small"
          loading={loading}
          columns={proxyColumns}
          dataSource={proxies}
          pagination={false}
          scroll={{ x: 'max-content' }}
          locale={{ emptyText: '暂无在线采集代理，启用源会停留在「等待代理」' }}
        />
      </Card>

      <Space wrap style={{ width: '100%', justifyContent: 'space-between' }}>
        <Space wrap>
          <Button type="primary" icon={<PlusOutlined />} onClick={openCreate}>
            新增订阅源
          </Button>
          <Input.Search
            allowClear
            placeholder="搜索名称或地址"
            style={{ width: 220 }}
            value={keyword}
            onChange={(event) => setKeyword(event.target.value)}
          />
        </Space>
        <Text type="secondary">
          共 {feeds.length} 个源 · 启用 {enabledCount} 个
        </Text>
      </Space>

      <Card size="small" styles={{ body: { padding: 0 } }}>
        <Table<FeedStatus>
          rowKey="id"
          size="middle"
          loading={loading}
          columns={columns}
          dataSource={filtered}
          pagination={false}
          scroll={{ x: 'max-content' }}
          locale={{ emptyText: feeds.length ? '没有匹配的订阅源' : '还没有订阅源，点「新增订阅源」添加' }}
          onRow={(feed) => ({
            onClick: () => openItems(feed),
            style: { cursor: 'pointer' },
          })}
        />
      </Card>

      <Text type="secondary" style={{ fontSize: 12 }}>
        <ReloadOutlined /> 采集任务由代理执行；点击任意一行可查看该源已抓取的条目，
        右上角菜单可「立即刷新」。
      </Text>

      <FeedFormModal
        open={formOpen}
        feed={editing}
        onCancel={() => setFormOpen(false)}
        onSaved={() => {
          setFormOpen(false);
          onChanged();
        }}
      />

      <FeedItemsDrawer
        open={drawerOpen}
        feed={active}
        onClose={() => setDrawerOpen(false)}
      />
    </Space>
  );
}
