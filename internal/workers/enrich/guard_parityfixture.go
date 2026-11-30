//go:build parityfixture

package enrich

// 对拍夹具专用构建（-tags parityfixture）：夹具的假图床在回环地址
// 上，Python 侧的出站守卫在夹具驱动里同样以 monkeypatch 关闭，
// 两侧同口径。生产构建不带此 tag，守卫恒开。
func init() {
	imageGuardDisabled = true
}
