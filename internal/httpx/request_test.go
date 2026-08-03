package httpx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// jsonRequestFixture 是严格 JSON 解码测试使用的最小目标实体。
type jsonRequestFixture struct {
	// Name 是唯一允许出现的请求字段。
	Name string `json:"name"`
}

// TestDecodeJSONRequiresApplicationJSON 验证缺失或错误媒体类型在读取正文前被分类。
func TestDecodeJSONRequiresApplicationJSON(t *testing.T) {
	// tests 覆盖缺失、错误和合法带参数的媒体类型。
	tests := []struct {
		// contentType 是待声明媒体类型。
		contentType string
		// accepted 表示是否应成功解码。
		accepted bool
	}{
		{contentType: "", accepted: false},
		{contentType: "text/plain", accepted: false},
		{contentType: "application/json; charset=utf-8", accepted: true},
	}
	for _, testCase := range tests {
		// Arrange：每个场景使用相同合法正文，仅改变媒体类型。
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"aster"}`))
		if testCase.contentType != "" {
			request.Header.Set("Content-Type", testCase.contentType)
		}
		recorder := httptest.NewRecorder()
		var destination jsonRequestFixture

		// Act：执行严格解码。
		err := DecodeJSON(recorder, request, &destination)

		// Assert：不支持类型返回稳定哨兵，合法类型完整填充实体。
		if testCase.accepted {
			if err != nil || destination.Name != "aster" {
				t.Fatalf("DecodeJSON(%q) = %+v, %v", testCase.contentType, destination, err)
			}
		} else if !errors.Is(err, ErrUnsupportedMediaType) {
			t.Fatalf("DecodeJSON(%q) error = %v", testCase.contentType, err)
		}
	}
}

// TestDecodeJSONRejectsUnknownMultipleAndOversizedBodies 验证严格结构、单值和 1 MiB 硬上限。
func TestDecodeJSONRejectsUnknownMultipleAndOversizedBodies(t *testing.T) {
	// bodies 列出三种必须拒绝的正文。
	bodies := []string{
		`{"name":"aster","extra":true}`,
		`{"name":"aster"}{"name":"second"}`,
		`{"name":"` + strings.Repeat("a", maxJSONBodyBytes) + `"}`,
	}
	for _, body := range bodies {
		// Arrange：声明正确媒体类型以隔离正文安全边界。
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		var destination jsonRequestFixture

		// Act / Assert：所有异常正文都必须返回错误。
		if err := DecodeJSON(recorder, request, &destination); err == nil {
			t.Fatalf("DecodeJSON() accepted invalid body length %d", len(body))
		}
	}
}
