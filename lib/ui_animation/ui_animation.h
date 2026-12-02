#ifndef UI_ANIMATION_H
#define UI_ANIMATION_H
#include <stdbool.h>
#include <stdint.h>
#ifdef __cplusplus
extern "C" {
#endif
/* 所有接口只允许应用/UI 所有者任务调用 */
void ui_animation_init(void);
void ui_animation_task(void);
void ui_animation_show_loading(void);
void ui_animation_show_error(void);
/* 后端返回 204 且当前无画面时的等待提示；已有画面时不要调用 */
void ui_animation_show_no_content(void);
void ui_animation_show_no_network(const char *ap_ssid);
typedef struct {
    const char *firmware;
    const char *ssid;
    const char *ip;
    const char *backend_url;
} ui_connecting_info_t;
void ui_animation_show_connecting(const ui_connecting_info_t *info);
void ui_animation_prepare_image_mode(void);
/* 底部 2px 被评分/提交条覆盖后必须失效，下一次进度更新才会恢复 */
void ui_animation_invalidate_bottom_bar(void);
/* 更新 banner 中间进度竖线，并清理底部评分/提交条 */
void ui_animation_update_progress(int percent);
void ui_animation_show_rating_bar(int rating);
void ui_animation_show_submit_bar(bool success);
#ifdef __cplusplus
}
#endif
#endif
