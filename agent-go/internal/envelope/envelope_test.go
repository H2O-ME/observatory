package envelope

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// Golden fixtures：每条用例的期望结果由 Python envelope.py 真实执行产生
// （agent-go/tools/gen_fixtures.py），Go 必须逐条对齐；分歧 = Go 实现 bug。
func loadFixtures(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/envelope_fixtures.json")
	if err != nil {
		t.Fatalf("读 fixtures 失败（先跑 python agent-go/tools/gen_fixtures.py）: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("fixtures 不是合法 JSON: %v", err)
	}
	return doc
}

func fixtureList(t *testing.T, doc map[string]any, key string) []map[string]any {
	t.Helper()
	list, ok := doc[key].([]any)
	if !ok {
		t.Fatalf("fixtures 缺少 %s", key)
	}
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		out = append(out, item.(map[string]any))
	}
	return out
}

func TestGoldenDecode(t *testing.T) {
	doc := loadFixtures(t)
	for _, c := range fixtureList(t, doc, "cases") {
		name := c["name"].(string)
		input := []byte(c["input"].(string))
		expectOK := c["expect_ok"].(bool)
		t.Run(name, func(t *testing.T) {
			env, err := Decode(input)
			if expectOK != (err == nil) {
				t.Fatalf("expect_ok=%v, got err=%v", expectOK, err)
			}
			if !expectOK {
				return
			}
			if name == "decode_oversized_ok" {
				// 大小校验只在编码侧（Python decode 不查大小）：超限信封合法解码，
				// 但 encode 必须失败——不参与往返比对。
				if _, err := Encode(env); err == nil {
					t.Fatalf("超限信封 encode 应失败")
				}
				return
			}
			// 往返一致：encode → decode → 字段相等（body 键序不构成语义，用 JSON 比对）。
			blob, err := Encode(env)
			if err != nil {
				t.Fatalf("roundtrip encode: %v", err)
			}
			again, err := Decode(blob)
			if err != nil {
				t.Fatalf("roundtrip decode: %v", err)
			}
			if again.ID != env.ID || again.Type != env.Type || again.TsMS != env.TsMS {
				t.Fatalf("roundtrip 字段漂移: %+v vs %+v", again, env)
			}
			a, _ := json.Marshal(env.Body)
			b, _ := json.Marshal(again.Body)
			if string(a) != string(b) {
				t.Fatalf("roundtrip body 漂移: %s vs %s", a, b)
			}
		})
	}
}

func TestGoldenEncodeSize(t *testing.T) {
	doc := loadFixtures(t)
	for _, c := range fixtureList(t, doc, "encode_cases") {
		name := c["name"].(string)
		expectOK := c["expect_ok"].(bool)
		t.Run(name, func(t *testing.T) {
			var env *Envelope
			if name == "encode_oversized" {
				env = NewEnvelope("heartbeat", map[string]any{"blob": strings.Repeat("x", MaxEnvelopeBytes+64*1024)}, 1, "")
			} else {
				env = NewEnvelope("ping", map[string]any{"a": 1}, 1, "")
			}
			_, err := Encode(env)
			if expectOK != (err == nil) {
				t.Fatalf("expect_ok=%v, got err=%v", expectOK, err)
			}
		})
	}
}

func TestGoldenBatches(t *testing.T) {
	doc := loadFixtures(t)
	for _, c := range fixtureList(t, doc, "batches") {
		name := c["name"].(string)
		kind := c["kind"].(string)
		expectOK := c["expect_ok"].(bool)
		input := c["input"]
		t.Run(name, func(t *testing.T) {
			switch kind {
			case "build":
				listRaw, ok := input.([]any)
				if !ok {
					t.Fatalf("build 用例输入必须是数组")
				}
				var items []*Envelope
				for i, raw := range listRaw {
					m := raw.(map[string]any)
					env, err := envelopeFromMapForTest(m)
					if err != nil {
						t.Fatalf("第 %d 条构造失败: %v", i, err)
					}
					items = append(items, env)
				}
				_, err := BuildUplinkBatch(items, "")
				if expectOK != (err == nil) {
					t.Fatalf("expect_ok=%v, got err=%v", expectOK, err)
				}
			case "parse":
				batch, err := ParseDownlinkBatch([]byte(input.(string)))
				if expectOK != (err == nil) {
					t.Fatalf("expect_ok=%v, got err=%v", expectOK, err)
				}
				if !expectOK {
					return
				}
				switch name {
				case "parse_ok_defaults":
					if len(batch.Items) != 1 || batch.ServerTimeMS != 0 || batch.AckID != "" {
						t.Fatalf("默认值不符: %+v", batch)
					}
				case "parse_unknown_type_ok":
					if len(batch.Items) != 1 {
						t.Fatalf("未知类型应放行")
					}
				case "parse_items_null_ok":
					if len(batch.Items) != 0 {
						t.Fatalf("items=null 应按空处理")
					}
				case "parse_ack_non_string_ok":
					if batch.AckID != "" || batch.ServerTimeMS != 0 {
						t.Fatalf("非法 ack_id/server_time_ms 应容错为默认: %+v", batch)
					}
				}
			}
		})
	}
}

func TestDecodeRejectsTrailingBracketOrBrace(t *testing.T) {
	base := `{"v":3,"id":"n1","t":"event","ts_ms":1,"body":{}}`
	for _, suffix := range []string{"]", "}", "]", "  ]"} {
		if _, err := Decode([]byte(base + suffix)); err == nil {
			t.Fatalf("尾随 %q 应被拒绝", suffix)
		}
	}
	// 尾随空白仍应合法。
	if _, err := Decode([]byte(base + " \r\n\t")); err != nil {
		t.Fatalf("尾随空白不应报错: %v", err)
	}
}

func TestDecodeNormalizesBodyNumbers(t *testing.T) {
	env, err := Decode([]byte(`{"v":3,"id":"n1","t":"config","ts_ms":1,"body":{"config":{"control_max_width":800,"scale":1.5,"enabled":true,"list":[1,2.25]}}}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	cfg, ok := env.Body["config"].(map[string]any)
	if !ok {
		t.Fatalf("body.config 类型不符: %T", env.Body["config"])
	}
	if got, ok := cfg["control_max_width"].(int64); !ok || got != 800 {
		t.Fatalf("整数应归一为 int64(800)，实际 %T(%v)", cfg["control_max_width"], cfg["control_max_width"])
	}
	if got, ok := cfg["scale"].(float64); !ok || got != 1.5 {
		t.Fatalf("小数应归一为 float64(1.5)，实际 %T(%v)", cfg["scale"], cfg["scale"])
	}
	if got, ok := cfg["enabled"].(bool); !ok || !got {
		t.Fatalf("布尔不应被改动: %T(%v)", cfg["enabled"], cfg["enabled"])
	}
	list, ok := cfg["list"].([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("数组类型不符: %#v", cfg["list"])
	}
	if got, ok := list[0].(int64); !ok || got != 1 {
		t.Fatalf("数组整数应归一为 int64(1)，实际 %T(%v)", list[0], list[0])
	}
	if got, ok := list[1].(float64); !ok || got != 2.25 {
		t.Fatalf("数组小数应归一为 float64(2.25)，实际 %T(%v)", list[1], list[1])
	}
}

// envelopeFromMapForTest 测试辅助：从 fixture map 构造信封（经严格校验路径）。
func envelopeFromMapForTest(m map[string]any) (*Envelope, error) {
	blob, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return Decode(blob)
}
