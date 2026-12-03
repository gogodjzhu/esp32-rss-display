package protocol

import "testing"

func TestTaskPayloadRoundTrip(t *testing.T) {
	task := &Task{ID: "t1", Kind: KindTranslate}
	want := TranslateRequest{Items: []TranslateItem{{ItemID: 1, Title: "Hello"}, {ItemID: 2, Title: "World"}}}
	if err := task.SetPayload(want); err != nil {
		t.Fatal(err)
	}
	var got TranslateRequest
	if err := task.PayloadInto(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 2 || got.Items[0].ItemID != 1 || got.Items[1].Title != "World" {
		t.Fatalf("payload 往返不符: %+v", got)
	}
}

func TestResultPayloadRoundTrip(t *testing.T) {
	result := &Result{ID: "r1", TaskID: "t1"}
	want := TranslateResponse{Items: []TranslateItemResult{{ItemID: 1, Text: "你好"}, {ItemID: 2, Error: "接口错误"}}}
	if err := result.SetPayload(want); err != nil {
		t.Fatal(err)
	}
	var got TranslateResponse
	if err := result.PayloadInto(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 2 || got.Items[0].Text != "你好" || got.Items[1].Error == "" {
		t.Fatalf("payload 往返不符: %+v", got)
	}
}

func TestPayloadMissing(t *testing.T) {
	task := &Task{ID: "t1", Kind: KindTranslate}
	if err := task.PayloadInto(&TranslateRequest{}); err == nil {
		t.Fatal("缺少 payload 应返回错误")
	}
	result := &Result{ID: "r1"}
	if err := result.PayloadInto(&TranslateResponse{}); err == nil {
		t.Fatal("缺少 payload 应返回错误")
	}
}
