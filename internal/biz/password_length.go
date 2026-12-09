package biz

import "errors"

// checkPasswordBytes 集中校验新密码长度：8–64 UTF-8 字节
// （Go len() 即字节数，不按码点计；#198 改密/找回确认处
// 同一口径、同一文案）。全部设密口改走此处，防再次漂移。
// 多字节字符按字节计：6 个汉字＝18 字节放行、22 个汉字＝
// 66 字节拒。
func checkPasswordBytes(pw string) error {
	if len(pw) < 8 {
		return errors.New("密码至少 8 字节")
	}
	if len(pw) > 64 {
		return errors.New("密码最多 64 字节")
	}
	return nil
}
