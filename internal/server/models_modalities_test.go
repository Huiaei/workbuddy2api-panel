package server

import (
	"reflect"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// 客户端怎么读模型能力，三种口径各认一种：
//   - magpie 的 live 目录读 modalities.input，读不到就当纯文本（图片附件直接禁用）；
//   - OpenRouter 系读 input_modalities / output_modalities；
//   - 我们自己的面板读 supports_images。
// 三者必须同时给出，且口径一致——用户 2026-11-25 实测「图片输入用不了」就是因为
// 只有第三种，magpie 拿到的是「没有多模态能力」。

func modalitiesOf(t *testing.T, entry map[string]any) (in, out []string) {
	t.Helper()
	raw, ok := entry["modalities"].(map[string]any)
	if !ok {
		t.Fatalf("modalities 缺失或形态不对: %#v", entry["modalities"])
	}
	inAny, ok := raw["input"].([]string)
	if !ok {
		t.Fatalf("modalities.input 不是 []string: %#v", raw["input"])
	}
	outAny, ok := raw["output"].([]string)
	if !ok {
		t.Fatalf("modalities.output 不是 []string: %#v", raw["output"])
	}
	return inAny, outAny
}

func TestModelEntryAdvertisesImageModality(t *testing.T) {
	entry := applyModelInfoFields(map[string]any{"id": "cn:glm-5.4"}, upstream.ModelInfo{
		ID:             "glm-5.4",
		SupportsImages: true,
	})
	in, out := modalitiesOf(t, entry)
	if want := []string{"text", "image"}; !reflect.DeepEqual(in, want) {
		t.Errorf("modalities.input = %v, want %v", in, want)
	}
	if want := []string{"text"}; !reflect.DeepEqual(out, want) {
		t.Errorf("modalities.output = %v, want %v", out, want)
	}
	// OpenRouter 风格的同义字段必须与 modalities 一致，不能各说各话。
	if got, _ := entry["input_modalities"].([]string); !reflect.DeepEqual(got, in) {
		t.Errorf("input_modalities = %v, want %v", got, in)
	}
	if got, _ := entry["output_modalities"].([]string); !reflect.DeepEqual(got, out) {
		t.Errorf("output_modalities = %v, want %v", got, out)
	}
	if entry["supports_images"] != true {
		t.Errorf("supports_images 应当保留: %#v", entry["supports_images"])
	}
}

func TestModelEntryTextOnlyModality(t *testing.T) {
	entry := applyModelInfoFields(map[string]any{"id": "cn:text-only"}, upstream.ModelInfo{ID: "text-only"})
	in, out := modalitiesOf(t, entry)
	if want := []string{"text"}; !reflect.DeepEqual(in, want) {
		t.Errorf("纯文本模型的 modalities.input = %v, want %v", in, want)
	}
	if want := []string{"text"}; !reflect.DeepEqual(out, want) {
		t.Errorf("modalities.output = %v, want %v", out, want)
	}
	if _, ok := entry["supports_images"]; ok {
		t.Errorf("纯文本模型不该有 supports_images: %#v", entry["supports_images"])
	}
}

// 空零值 ModelInfo（上游没下发富字段）也必须有 modalities：magpie 对「字段缺失」
// 与「纯文本」是同一种处理，但显式给出能避免它把条目当成未解析。
func TestModelEntryAlwaysHasModalities(t *testing.T) {
	entry := applyModelInfoFields(map[string]any{"id": "cn:x"}, upstream.ModelInfo{})
	modalitiesOf(t, entry)
}
