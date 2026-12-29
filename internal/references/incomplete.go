package references

import (
	"errors"
	"time"
)

// ErrIncompleteReference 表示请求成功，但资料尚不足以确定分季或集序。
var ErrIncompleteReference = errors.New("参照资料暂不完整")

// IncompleteReferenceRetryInterval 限制资料不足时的重试频率，不延长有效映射的期限。
const IncompleteReferenceRetryInterval = time.Minute

// IsIncompleteReference 仅在所有错误分支都属于资料不足时返回 true，
// 防止来源聚合后把网络失败、取消或格式错误也当作可降级结果。
func IsIncompleteReference(err error) bool {
	if err == nil {
		return false
	}
	if err == ErrIncompleteReference {
		return true
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		children := wrapped.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !IsIncompleteReference(child) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return IsIncompleteReference(wrapped.Unwrap())
	default:
		return false
	}
}
