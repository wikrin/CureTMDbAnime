package model

import (
	"fmt"
	"maps"

	"github.com/mitchellh/mapstructure"
)

type IntPair struct {
	Season  int `json:"season"`
	Episode int `json:"episode"`
}

// 使用 mapstructure 解码 map[string]any 到目标结构体
func decodeWithMapstructure(rawData map[string]any, result any) error {
	err := mapstructure.Decode(rawData, &result)
	if err != nil {
		return fmt.Errorf("mapstructure.Decode 解码失败: %w", err)
	}
	return nil
}

// 在副本中覆盖实际输出的字段，省略的字段仍可由 Other 提供。
func tmdbFields(other map[string]any) map[string]any {
	if other == nil {
		return make(map[string]any)
	}
	return maps.Clone(other)
}

func setOptional[T any](fields map[string]any, name string, value *T) {
	if value != nil {
		fields[name] = value
	}
}
