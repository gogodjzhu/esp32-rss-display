#include "backend_client.h"
#include "ui_limits.h"
#include <cJSON.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

net_result_t backend_client_next(const app_config_t *config, content_item_t *out)
{
    char base[CONTENT_URL_MAX];
    char url[CONTENT_URL_MAX + 16];
    net_result_t result = {.error = ESP_ERR_INVALID_ARG};
    if (!config_model_next_url(config, base, sizeof(base))) return result;
    // 告知后端本次可展示的行情条数；旧地址已有查询串时改用 &
    int n = snprintf(url, sizeof(url), "%s%csize=%d", base,
                     strchr(base, '?') ? '&' : '?', UI_STOCK_MAX);
    if (n < 0 || (size_t)n >= sizeof(url)) return result;
    http_blob_t body;
    result = http_transport_get(url, config, 4096, 10000, &body);
    /* HTTP 204：后端当前没有可返回的内容。传输层只把 200 视为正常，这里
     * 将其还原为成功的空结果，保留 http_status 供调用方识别，不能当作条目。 */
    if (result.http_status == 204) {
        *out = (content_item_t){0};
        result.error = ESP_OK;
        return result;
    }
    if (result.error != ESP_OK) return result;
    if (memchr(body.data, 0, body.size) || !content_item_parse((const char *)body.data, out))
        result.error = ESP_ERR_INVALID_RESPONSE;
    free(body.data);
    return result;
}

backend_next_result_t backend_client_classify_next(const net_result_t *result)
{
    /* 状态码优先：204 即使伴随长度/读取错误也仍表示“暂无内容” */
    if (result->http_status == 204) return BACKEND_NEXT_NO_CONTENT;
    return result->error == ESP_OK ? BACKEND_NEXT_CONTENT : BACKEND_NEXT_FAILURE;
}

net_result_t backend_client_rate(const app_config_t *config, uint32_t item_id, int rating)
{
    char url[CONTENT_URL_MAX];
    net_result_t result = {.error = ESP_ERR_INVALID_ARG};
    if (rating < 1 || rating > 5 || !config_model_rating_url(config, item_id, url, sizeof(url))) return result;
    cJSON *root = cJSON_CreateObject();
    if (!root || !cJSON_AddNumberToObject(root, "rating", rating)
        || !cJSON_AddStringToObject(root, "device_id", config->device_id)) {
        cJSON_Delete(root);
        result.error = ESP_ERR_NO_MEM;
        return result;
    }
    char *json = cJSON_PrintUnformatted(root);
    cJSON_Delete(root);
    if (!json) { result.error = ESP_ERR_NO_MEM; return result; }
    result = http_transport_post(url, config, json);
    free(json);
    return result;
}
