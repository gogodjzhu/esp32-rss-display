import { useEffect, useState } from 'react';
import {
  Alert,
  App,
  Badge,
  Button,
  Card,
  Col,
  Descriptions,
  Input,
  InputNumber,
  Row,
  Skeleton,
  Space,
  Switch,
  Tag,
  Tooltip,
  Typography,
  theme,
} from 'antd';
import {
  CheckCircleOutlined,
  ClockCircleOutlined,
  FilterOutlined,
  ReloadOutlined,
  SettingOutlined,
} from '@ant-design/icons';
import { api } from '../api';
import { formatTime, fromNow } from '../format';
import type { AdminConfig, InterestStatus, TranslationStatus } from '../types';

const { Text } = Typography;

/** 颜色与文字共同表达服务状态，避免仅靠颜色区分。 */
function ServiceState({ status }: { status: InterestStatus }) {
  if (!status.configured) return <Tag color="default"><Badge status="default" text="未配置密钥" /></Tag>;
  if (status.paused) return <Tag color="warning"><Badge status="warning" text="评分已暂停" /></Tag>;
  if (status.processing > 0) return <Tag color="processing"><Badge status="processing" text="正在评分" /></Tag>;
  return <Tag color="success" icon={<CheckCircleOutlined />}>服务就绪</Tag>;
}

/** 标题翻译状态标签；按开关、运行、冷却和待处理队列依次判断。 */
function TranslationState({ status }: { status: TranslationStatus }) {
  if (!status.enabled) return <Tag color="default"><Badge status="default" text="已关闭" /></Tag>;
  if (status.cooling_down) return <Tag color="warning"><Badge status="warning" text="冷却中" /></Tag>;
  if (status.running || status.processing > 0) return <Tag color="processing"><Badge status="processing" text="正在翻译" /></Tag>;
  if (status.pending > 0) return <Tag color="processing"><Badge status="processing" text="等待翻译" /></Tag>;
  if (status.failed > 0) return <Tag color="warning"><Badge status="warning" text="等待重试" /></Tag>;
  return <Tag color="success" icon={<CheckCircleOutlined />}>服务就绪</Tag>;
}

export function ConfigPage() {
  const { message, modal } = App.useApp();
  const { token } = theme.useToken();
  const [config, setConfig] = useState<AdminConfig | null>(null);
  const [configError, setConfigError] = useState('');
  const [retry, setRetry] = useState(0);
  const [savingTranslation, setSavingTranslation] = useState(false);

  // 兴趣偏好与阈值单独维护编辑态，只有显式点击保存才提交。
  const [preferences, setPreferences] = useState('');
  const [threshold, setThreshold] = useState<number | null>(3);
  const [savingInterest, setSavingInterest] = useState(false);

  const [status, setStatus] = useState<InterestStatus | null>(null);
  const [statusError, setStatusError] = useState('');
  const [statusRetry, setStatusRetry] = useState(0);
  const [retrying, setRetrying] = useState(false);
  const [rescoring, setRescoring] = useState(false);

  // 翻译状态与兴趣状态完全独立，各自维护错误与刷新节奏。
  const [translationStatus, setTranslationStatus] = useState<TranslationStatus | null>(null);
  const [translationStatusError, setTranslationStatusError] = useState('');
  const [translationStatusRetry, setTranslationStatusRetry] = useState(0);
  const [translationRetrying, setTranslationRetrying] = useState(false);

  useEffect(() => {
    let active = true;
    setConfigError('');
    api.getConfig().then(
      (value) => {
        if (!active) return;
        setConfig(value);
        // 首次加载时同步编辑态；后续保存由保存逻辑自行回填。
        setPreferences(value.interest_preferences ?? '');
        setThreshold(value.interest_threshold ?? 3);
      },
      (err: Error) => { if (active) setConfigError(err.message); },
    );
    return () => { active = false; };
  }, [retry]);

  // 服务状态单独刷新，避免丢弃尚未保存的偏好编辑。
  useEffect(() => {
    let active = true;
    setStatusError('');
    const refresh = () => api.interestStatus().then(
      (value) => { if (active) { setStatus(value); setStatusError(''); } },
      (err: Error) => { if (active) setStatusError(err.message); },
    );
    void refresh();
    const timer = window.setInterval(() => { void refresh(); }, 15000);
    return () => { active = false; window.clearInterval(timer); };
  }, [statusRetry]);

  // 翻译状态每 15 秒自动刷新；手动刷新与开关保存后通过递增 retry 立即重取。
  useEffect(() => {
    let active = true;
    setTranslationStatusError('');
    const refresh = () => api.translationStatus().then(
      (value) => { if (active) { setTranslationStatus(value); setTranslationStatusError(''); } },
      (err: Error) => { if (active) setTranslationStatusError(err.message); },
    );
    void refresh();
    const timer = window.setInterval(() => { void refresh(); }, 15000);
    return () => { active = false; window.clearInterval(timer); };
  }, [translationStatusRetry]);

  async function toggleTranslation(checked: boolean) {
    setSavingTranslation(true);
    try {
      // 只提交翻译字段，不覆盖兴趣偏好与阈值。
      setConfig(await api.updateConfig({ translation_enabled: checked }));
      // 保存后立即重取状态，让开关与队列计数保持一致。
      setTranslationStatusRetry((value) => value + 1);
      message.success('配置已保存');
    } catch (err) {
      message.error(err instanceof Error ? err.message : String(err));
    } finally {
      setSavingTranslation(false);
    }
  }

  async function retryTranslationFailed() {
    setTranslationRetrying(true);
    try {
      setTranslationStatus(await api.translationRetry());
      setTranslationStatusError('');
      message.success('已触发翻译失败重试');
    } catch (err) {
      message.error(err instanceof Error ? err.message : String(err));
    } finally {
      setTranslationRetrying(false);
    }
  }

  async function saveInterest() {
    // 阈值限制在 0..5 并按步长 0.1 取整，避免浮点误差写进配置。
    const raw = threshold ?? config?.interest_threshold ?? 3;
    const value = Math.min(5, Math.max(0, Math.round(raw * 10) / 10));
    setSavingInterest(true);
    try {
      const saved = await api.updateConfig({
        interest_preferences: preferences.trim(),
        interest_threshold: value,
      });
      setConfig(saved);
      setPreferences(saved.interest_preferences ?? '');
      setThreshold(saved.interest_threshold ?? 3);
      message.success('兴趣过滤配置已保存');
    } catch (err) {
      message.error(err instanceof Error ? err.message : String(err));
    } finally {
      setSavingInterest(false);
    }
  }

  async function retryFailed() {
    setRetrying(true);
    try {
      setStatus(await api.interestRetry());
      message.success('已恢复并触发失败条目重试');
    } catch (err) {
      message.error(err instanceof Error ? err.message : String(err));
    } finally {
      setRetrying(false);
    }
  }

  function confirmRescore() {
    modal.confirm({
      title: '重新评分所有开启过滤源的条目？',
      content: '将按当前兴趣偏好重评保留期内的条目，并产生模型调用费用。旧评分立即失效；设备保留当前画面，新推送需等待评分完成并达到阈值。',
      okText: '开始重新评分',
      cancelText: '取消',
      onOk: async () => {
        setRescoring(true);
        try {
          setStatus(await api.interestRescore());
          message.success('已开始重新评分');
        } catch (err) {
          message.error(err instanceof Error ? err.message : String(err));
          // 抛出让弹窗保持打开，用户可以重试
          throw err;
        } finally {
          setRescoring(false);
        }
      },
    });
  }

  const reloadConfig = () => setRetry(retry + 1);
  const reloadStatus = () => setStatusRetry(statusRetry + 1);
  const reloadTranslationStatus = () => setTranslationStatusRetry((value) => value + 1);
  // 仅在翻译开启且存在失败条目或错误时允许手动重试，避免空转。
  const translationRetryDisabled = !translationStatus
    || !translationStatus.enabled
    || translationRetrying
    || (translationStatus.failed === 0 && !translationStatus.last_error);
  const hasUnsavedChanges = Boolean(config && (
    preferences.trim() !== config.interest_preferences || threshold !== config.interest_threshold
  ));
  const serviceActionsDisabled = !status?.configured || retrying || rescoring;
  const panelStyle = {
    padding: 20,
    borderRadius: token.borderRadiusLG,
    background: token.colorFillAlter,
    border: `1px solid ${token.colorBorderSecondary}`,
    height: '100%',
  };

  return (
    <Space direction="vertical" size={12} style={{ width: '100%' }}>
      <Card
        title={(
          <Space size={8} wrap>
            <span>标题翻译</span>
            {translationStatus && <TranslationState status={translationStatus} />}
          </Space>
        )}
        extra={(
          <Tooltip title="刷新翻译服务状态">
            <Button
              type="text"
              size="small"
              icon={<ReloadOutlined />}
              onClick={reloadTranslationStatus}
              aria-label="刷新翻译状态"
            />
          </Tooltip>
        )}
      >
        <Row gutter={[28, 16]}>
          <Col xs={24} lg={14}>
            {configError ? (
              <Alert
                type="error"
                message={configError}
                action={<Button size="small" onClick={reloadConfig}>重试</Button>}
              />
            ) : !config ? <Skeleton active paragraph={{ rows: 2 }} /> : (
              <Space direction="vertical" size={12} style={{ width: '100%' }}>
                <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 16 }}>
                  <div>
                    <Text strong>翻译英文标题</Text>
                    <div><Text type="secondary">开启后自动翻译，设备优先展示中文标题。</Text></div>
                  </div>
                  <Switch
                    checked={config.translation_enabled}
                    loading={savingTranslation}
                    onChange={(checked) => void toggleTranslation(checked)}
                    aria-label="标题翻译开关"
                  />
                </div>
                <Descriptions
                  size="small"
                  column={1}
                  colon={false}
                  labelStyle={{ width: 80, color: token.colorTextSecondary }}
                  items={[
                    { key: 'save', label: '生效方式', children: '切换即保存，关闭后显示原标题' },
                    { key: 'retry', label: '失败处理', children: '冷却后自动重试，不影响其他标题' },
                  ]}
                />
              </Space>
            )}
          </Col>

          <Col xs={24} lg={10}>
            <div style={{ ...panelStyle, padding: 16 }}>
              <Space direction="vertical" size={10} style={{ width: '100%' }}>
                <Space size={8} wrap>
                  <SettingOutlined style={{ color: token.colorTextSecondary }} />
                  <Text strong>翻译服务</Text>
                  <Text type="secondary" style={{ fontSize: 12 }}>每 15 秒刷新</Text>
                </Space>

                {translationStatusError && (
                  <Alert
                    type="error"
                    showIcon
                    message={translationStatusError}
                    action={<Button size="small" onClick={reloadTranslationStatus}>重试</Button>}
                  />
                )}

                {!translationStatus && !translationStatusError ? <Skeleton active paragraph={{ rows: 3 }} /> : translationStatus && (
                  <>
                    <Space size={[4, 4]} wrap>
                      <Tag>待翻译 <strong>{translationStatus.pending}</strong></Tag>
                      <Tag color={translationStatus.processing > 0 ? 'processing' : undefined}>翻译中 <strong>{translationStatus.processing}</strong></Tag>
                      <Tag color={translationStatus.succeeded > 0 ? 'success' : undefined}>已翻译 <strong>{translationStatus.succeeded}</strong></Tag>
                      <Tag>无需翻译 <strong>{translationStatus.skipped}</strong></Tag>
                      <Tag color={translationStatus.failed > 0 ? 'error' : undefined}>失败 <strong>{translationStatus.failed}</strong></Tag>
                    </Space>
                    <Descriptions
                      size="small"
                      column={1}
                      colon={false}
                      labelStyle={{ width: 80, color: token.colorTextSecondary }}
                      contentStyle={{ minWidth: 0 }}
                      items={[
                        {
                          key: 'success',
                          label: '最近成功',
                          children: translationStatus.last_success_at ? (
                            <Tooltip title={formatTime(translationStatus.last_success_at)}>
                              <time dateTime={translationStatus.last_success_at}>{fromNow(translationStatus.last_success_at)}</time>
                            </Tooltip>
                          ) : <Text type="secondary">尚无成功记录</Text>,
                        },
                        {
                          key: 'retry',
                          label: '下次重试',
                          children: translationStatus.next_retry_at ? (
                            <Tooltip title={formatTime(translationStatus.next_retry_at)}>
                              <time dateTime={translationStatus.next_retry_at}>{fromNow(translationStatus.next_retry_at)}</time>
                            </Tooltip>
                          ) : <Text type="secondary">暂无计划</Text>,
                        },
                      ]}
                    />
                    {translationStatus.last_error ? (
                      <Alert
                        type={translationStatus.enabled ? 'warning' : 'info'}
                        showIcon
                        message={translationStatus.last_error}
                        style={{ overflowWrap: 'anywhere', padding: '6px 10px' }}
                      />
                    ) : (
                      <Text type="secondary" style={{ fontSize: 12 }}>
                        <CheckCircleOutlined style={{ color: token.colorSuccess, marginRight: 6 }} />
                        当前无翻译错误
                      </Text>
                    )}
                    <Space size={8} wrap>
                      <Button
                        size="small"
                        icon={<ReloadOutlined />}
                        loading={translationRetrying}
                        disabled={translationRetryDisabled}
                        onClick={() => void retryTranslationFailed()}
                      >
                        重试失败
                      </Button>
                      <Text type="secondary" style={{ fontSize: 12 }}>仅重试失败条目</Text>
                    </Space>
                  </>
                )}
              </Space>
            </div>
          </Col>
        </Row>
      </Card>

      <Card
        title={(
          <Space size={8} wrap>
            <FilterOutlined />
            <span>兴趣过滤</span>
            {status && <ServiceState status={status} />}
          </Space>
        )}
        extra={(
          <Tooltip title="刷新评分服务状态，不影响未保存的偏好">
            <Button
              type="text"
              size="small"
              icon={<ReloadOutlined />}
              onClick={reloadStatus}
              aria-label="刷新评分状态"
            />
          </Tooltip>
        )}
      >
        <Row gutter={[28, 24]}>
          <Col xs={24} lg={14}>
            {configError ? (
              <Alert
                type="error"
                showIcon
                message={configError}
                action={<Button size="small" onClick={reloadConfig}>重试</Button>}
              />
            ) : !config ? <Skeleton active paragraph={{ rows: 6 }} /> : (
              <Space direction="vertical" size={20} style={{ width: '100%' }}>
                <div>
                  <Space size={8} wrap style={{ marginBottom: 8 }}>
                    <Text strong>兴趣偏好</Text>
                    {hasUnsavedChanges && <Tag color="gold">有未保存的修改</Tag>}
                  </Space>
                  <Input.TextArea
                    autoSize={{ minRows: 5, maxRows: 10 }}
                    value={preferences}
                    onChange={(event) => setPreferences(event.target.value)}
                    placeholder="例如：关注 AI、编程与硬件；不关心娱乐八卦和营销软文。"
                    aria-label="兴趣偏好"
                    disabled={savingInterest}
                  />
                  <div style={{ marginTop: 8 }}>
                    <Text type="secondary" style={{ fontSize: 12 }}>
                      描述喜欢和排除的主题，最多 2000 字。修改偏好会自动重评，旧评分立即失效。
                    </Text>
                  </div>
                </div>

                <div>
                  <Text strong style={{ display: 'block', marginBottom: 8 }}>推送阈值</Text>
                  <Space size={10} wrap>
                    <InputNumber
                      min={0}
                      max={5}
                      step={0.1}
                      precision={1}
                      value={threshold}
                      onChange={(value) => setThreshold(value)}
                      style={{ width: 112 }}
                      aria-label="兴趣评分阈值"
                      disabled={savingInterest}
                    />
                    <Text type="secondary">/ 5</Text>
                    <Tag>评分 ≥ 阈值才推送</Tag>
                  </Space>
                  <div style={{ marginTop: 8 }}>
                    <Text type="secondary" style={{ fontSize: 12 }}>
                      仅改阈值不重新调用模型。阈值 0 仍需有效评分，阈值 5 只接受满分。
                    </Text>
                  </div>
                </div>

                <Space size={12} wrap>
                  <Button type="primary" loading={savingInterest} onClick={() => void saveInterest()}>
                    保存兴趣配置
                  </Button>
                  <Text type="secondary" style={{ fontSize: 12 }}>对开启「兴趣过滤」的订阅源生效</Text>
                </Space>
              </Space>
            )}
          </Col>

          <Col xs={24} lg={10}>
            <div style={panelStyle}>
              <Space direction="vertical" size={16} style={{ width: '100%' }}>
                <Space size={8}>
                  <SettingOutlined style={{ color: token.colorTextSecondary }} />
                  <Text strong>评分服务</Text>
                  <Tag bordered={false}>自动刷新 · 15 秒</Tag>
                </Space>

                {statusError && (
                  <Alert
                    type="error"
                    showIcon
                    message="无法更新服务状态"
                    description={statusError}
                    action={<Button size="small" onClick={reloadStatus}>重试</Button>}
                  />
                )}

                {!status && !statusError ? <Skeleton active paragraph={{ rows: 4 }} /> : status && (
                  <>
                    <Descriptions
                      size="small"
                      column={1}
                      colon={false}
                      labelStyle={{ width: 80, color: token.colorTextSecondary }}
                      contentStyle={{ minWidth: 0 }}
                      items={[
                        {
                          key: 'model',
                          label: '当前模型',
                          children: <Text code style={{ overflowWrap: 'anywhere' }}>{status.model || '未配置'}</Text>,
                        },
                        {
                          key: 'success',
                          label: '最近成功',
                          children: status.last_success_at ? (
                            <Tooltip title={formatTime(status.last_success_at)}>
                              <Space size={6} style={{ color: token.colorText }}>
                                <ClockCircleOutlined style={{ color: token.colorTextSecondary }} />
                                <time dateTime={status.last_success_at}>{fromNow(status.last_success_at)}</time>
                              </Space>
                            </Tooltip>
                          ) : <Text type="secondary">尚无成功记录</Text>,
                        },
                        {
                          key: 'queue',
                          label: '条目状态',
                          children: (
                            <Space size={[4, 8]} wrap>
                              <Tag>待评分 <strong>{status.pending}</strong></Tag>
                              <Tag color={status.processing > 0 ? 'processing' : undefined}>处理中 <strong>{status.processing}</strong></Tag>
                              <Tag color={status.succeeded > 0 ? 'success' : undefined}>已评分 <strong>{status.succeeded}</strong></Tag>
                              <Tag color={status.failed > 0 ? 'error' : undefined}>失败 <strong>{status.failed}</strong></Tag>
                            </Space>
                          ),
                        },
                      ]}
                    />

                    {status.last_error ? (
                      <Alert
                        type={status.paused || !status.configured ? 'warning' : 'error'}
                        showIcon
                        message={status.paused ? '评分已暂停' : !status.configured ? '尚未配置评分服务' : '最近评分异常'}
                        description={status.last_error}
                        style={{ overflowWrap: 'anywhere' }}
                      />
                    ) : (
                      <Space size={6}>
                        <CheckCircleOutlined style={{ color: token.colorSuccess }} />
                        <Text type="secondary" style={{ fontSize: 12 }}>当前无服务错误</Text>
                      </Space>
                    )}

                    <div style={{ borderTop: `1px solid ${token.colorBorderSecondary}`, paddingTop: 16 }}>
                      <Space size={8} wrap>
                        <Button
                          size="small"
                          icon={<ReloadOutlined />}
                          loading={retrying}
                          disabled={serviceActionsDisabled}
                          onClick={() => void retryFailed()}
                        >
                          {status.paused ? '恢复并重试' : '重试失败'}
                        </Button>
                        <Tooltip title={hasUnsavedChanges ? '请先保存兴趣配置，再按新偏好重新评分' : '按已保存的偏好重新评分，会产生调用费用'}>
                          <span>
                            <Button
                              size="small"
                              loading={rescoring}
                              disabled={serviceActionsDisabled || hasUnsavedChanges}
                              onClick={confirmRescore}
                            >
                              重新评分全部
                            </Button>
                          </span>
                        </Tooltip>
                      </Space>
                      <div style={{ marginTop: 8 }}>
                        <Text type="secondary" style={{ fontSize: 12 }}>重试仅处理失败条目；全部重评会重新调用模型。</Text>
                      </div>
                    </div>
                  </>
                )}
              </Space>
            </div>
          </Col>
        </Row>
      </Card>
    </Space>
  );
}