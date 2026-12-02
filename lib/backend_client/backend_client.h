#ifndef BACKEND_CLIENT_H
#define BACKEND_CLIENT_H
#include "content_item.h"
#include "http_transport.h"
#ifdef __cplusplus
extern "C" {
#endif

/* 后端 next 结果分类。HTTP 204 表示后端当前没有符合条件的内容：
 * 这是正常的空结果，不是传输/协议故障，也不代表已经展示过条目。
 * 调用方应保留当前画面、丢弃未展示候选，并间隔一段时间后重试。 */
typedef enum {
    BACKEND_NEXT_CONTENT,    /* 有可展示条目 */
    BACKEND_NEXT_NO_CONTENT, /* HTTP 204：暂无内容 */
    BACKEND_NEXT_FAILURE,    /* 传输或协议错误 */
} backend_next_result_t;

/* 暂无内容时的重试间隔：避免空结果导致紧密循环，同时给后端恢复留出时间 */
#define BACKEND_NO_CONTENT_RETRY_MS 30000

/* next 请求在 HTTP 204 时返回 error=ESP_OK、http_status=204，且 out 清零；
 * 调用方必须结合 http_status 判断，不能只凭 error 展示内容。 */
net_result_t backend_client_next(const app_config_t *config, content_item_t *out);
net_result_t backend_client_rate(const app_config_t *config, uint32_t item_id, int rating);

/* 按 http_status/error 分类 next 结果；204 优先于 error 判定，确保空结果不被计入故障 */
backend_next_result_t backend_client_classify_next(const net_result_t *result);
#ifdef __cplusplus
}
#endif
#endif
