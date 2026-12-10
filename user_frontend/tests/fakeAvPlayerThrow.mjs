// 动态 import 永远抛错的假 avplayer：模拟类预加载失败
// （preloadSoftPlayerClass 的失败路径）。
throw new Error('mock avplayer load failure')
