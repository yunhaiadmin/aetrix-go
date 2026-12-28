package listprojection

// 真库测试 DSN 护栏：MB_TEST_DATABASE_URL 非回环时 init 即 panic，
// 防误指生产库跑 DROP/CREATE 用例（见 internal/testdbguard）。
import _ "github.com/yunhaiadmin/aetrix-go/internal/testdbguard"
