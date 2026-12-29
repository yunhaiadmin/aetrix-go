package coverrotation

// frame.go —— 拼贴模板的固定框架图层缓存（2026-12-29 方案 B）。
//
// 友站式撕纸拼贴（templateCollage）里只有左侧 hero 照片随库/轮次变化；
// 深色底 #171D37、奶油撕边带、半透明胶带、顶左 8 条白斜线与右侧三行
// 文字块对所有渲染完全固定。这里把不随 hero 变化的部分抽成两层：
//
//   - collageBase（与库无关，懒建一次、全渲染器只读共享）：
//       underlay  深色底＋奶油撕边（不透明 RGBA）
//       photoMask 贴照片的锯齿窗蒙版（Alpha）
//       staticFG  胶带＋白斜线（透明底 RGBA，预乘 alpha）
//   - collageFrameCache（按库/标题/版本分键、有界并发安全）：
//       fg        透明底 RGBA = staticFG 拷贝 ＋ 右侧三行文字块
//
// 合成顺序与原逐层直画等价（Porter-Duff Over 可结合）：
//   canvas = underlay → 贴 coverFit(hero) 经 photoMask → 叠 fg。
//
// 于是每日重绘只剩「hero 解码（srcCache 命中则免）＋ coverFit ＋ 贴入
// 窗口 ＋ WebP 编码」，文字排印、多边形扫描与蒙版绘制全部命中缓存；
// 框架像素在所有渲染里逐字节一致。缓存键含 coverRenderVersion 与字体
// 文件版本（fontLoader.versionKey），几何常量或字体文件一变即失效。

import (
	"image"
	"image/color"
	"image/draw"
	mathrand "math/rand"
	"sync"
)

// collageFrameCacheMaxBytes 是框架前景缓存上限（与 srcCache 同值
// 128MiB）：每项全画布 RGBA 为 1920×1080×4 ≈ 8.3MB，上限约 16 个库
// （线上 15 个库刚好全装下）；超限淘汰最早插入的项，不整表清空。
const collageFrameCacheMaxBytes = 128 << 20

// collageBase 是与库无关的拼贴底与固定蒙版（建好后只读，可并发共享）。
type collageBase struct {
	underlay  *image.RGBA  // 深色底＋奶油撕边（不透明）
	photoMask *image.Alpha // 照片窗口（锯齿撕边多边形）
	staticFG  *image.RGBA  // 胶带＋顶左 8 条白斜线（透明底，预乘 alpha）
}

// buildCollageBase 按原 templateCollage 的图层次序与随机数消费顺序
// （图区右、图区底、外圈右、外圈底）构建固定底层与蒙版。
func buildCollageBase() *collageBase {
	rnd := mathrand.New(mathrand.NewSource(collageSeed))
	photoPoly := collagePhotoPoly(rnd)
	outerPoly := collageOuterPoly(rnd)

	underlay := image.NewRGBA(image.Rect(0, 0, CanvasW, CanvasH))
	fillAll(underlay, collageNavy)
	creamMask := polyMask(CanvasW, CanvasH, outerPoly)
	draw.DrawMask(underlay, underlay.Bounds(),
		image.NewUniform(collageCream), image.Point{}, creamMask, image.Point{}, draw.Over)

	staticFG := image.NewRGBA(image.Rect(0, 0, CanvasW, CanvasH))
	// 胶带（半透明灰白，末端 5 点锯齿）→ 顶左 8 条白斜线。
	tapeMask := polyMask(CanvasW, CanvasH, collageTapePoly())
	draw.DrawMask(staticFG, staticFG.Bounds(),
		image.NewUniform(collageTape), image.Point{}, tapeMask, image.Point{}, draw.Over)
	slashMask := polyMask(CanvasW, CanvasH, collageSlashPolys()...)
	draw.DrawMask(staticFG, staticFG.Bounds(),
		image.NewUniform(color.RGBA{255, 255, 255, 255}), image.Point{}, slashMask, image.Point{}, draw.Over)

	return &collageBase{
		underlay:  underlay,
		photoMask: polyMask(CanvasW, CanvasH, photoPoly),
		staticFG:  staticFG,
	}
}

// collageFrameKey 是框架前景缓存键：库标识（GUID 优先，空则 id）＋
// 渲染后的标题＋派生英文词＋文字块中心 x＋渲染/字体版本串。
type collageFrameKey struct {
	owner string
	title string
	word  string
	cx    int
	ver   string
}

type collageFrameEntry struct {
	img  *image.RGBA
	size int64
	seq  uint64
}

// collageFrameCache 是有界并发安全的框架前景缓存（互斥锁＋最早插入
// 淘汰，不做 LRU 链表；命中不改变淘汰序）。
type collageFrameCache struct {
	mu       sync.Mutex
	maxBytes int64
	items    map[collageFrameKey]*collageFrameEntry
	bytes    int64
	seq      uint64
	hits     uint64
	misses   uint64
}

func newCollageFrameCache(maxBytes int64) *collageFrameCache {
	if maxBytes <= 0 {
		maxBytes = collageFrameCacheMaxBytes
	}
	return &collageFrameCache{maxBytes: maxBytes, items: make(map[collageFrameKey]*collageFrameEntry)}
}

// get 命中返回缓存的前景图层；未命中返回 nil。返回的图只读，调用方
// 只能把它当源图层叠到自己的画布上。
func (c *collageFrameCache) get(key collageFrameKey) *image.RGBA {
	c.mu.Lock()
	defer c.mu.Unlock()
	if it, ok := c.items[key]; ok {
		c.hits++
		return it.img
	}
	c.misses++
	return nil
}

// put 存入前景图层并返回最终保存的图（并发下同键先到者胜出，保证
// 所有调用方拿到同一个稳定对象）。超上限按 seq 从小到大淘汰旧项，
// 单项比上限还大时不缓存（返回传入的图）。
func (c *collageFrameCache) put(key collageFrameKey, img *image.RGBA) *image.RGBA {
	size := int64(len(img.Pix))
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.items[key]; ok {
		return old.img
	}
	if size > c.maxBytes {
		return img
	}
	for c.bytes+size > c.maxBytes && len(c.items) > 0 {
		var oldestKey collageFrameKey
		var oldestSeq uint64
		first := true
		for k, it := range c.items {
			if first || it.seq < oldestSeq {
				oldestKey, oldestSeq, first = k, it.seq, false
			}
		}
		c.bytes -= c.items[oldestKey].size
		delete(c.items, oldestKey)
	}
	c.seq++
	c.items[key] = &collageFrameEntry{img: img, size: size, seq: c.seq}
	c.bytes += size
	return img
}

// stats 返回缓存命中/未命中计数（单测观测用）。
func (c *collageFrameCache) stats() (hits, misses uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}

// frameCache 惰性保证缓存非 nil（零值 FileRenderer 也安全）。
func (fr *FileRenderer) frameCache() *collageFrameCache {
	fr.framesOnce.Do(func() {
		if fr.frames == nil {
			fr.frames = newCollageFrameCache(collageFrameCacheMaxBytes)
		}
	})
	return fr.frames
}

// collageLayerBase 惰性构建一次与库无关的拼贴底/蒙版。
func (fr *FileRenderer) collageLayerBase() *collageBase {
	fr.baseOnce.Do(func() {
		if fr.base == nil {
			fr.base = buildCollageBase()
		}
	})
	return fr.base
}

// collageFrameKeyFor 按（库标识、渲染后的标题、字体版本）算出框架
// 缓存键；word 由 collageWord(titleText) 派生，cx 固定 collageTextCX，
// ver 含渲染器逻辑版本与三档字体文件版本串。
func (fr *FileRenderer) collageFrameKeyFor(owner, titleText string) (collageFrameKey, color.RGBA) {
	word, end := collageWord(titleText)
	return collageFrameKey{
		owner: owner,
		title: titleText,
		word:  word,
		cx:    collageTextCX,
		ver:   coverRenderVersion + "|" + fr.fonts.versionKey(),
	}, end
}

// collageForeground 取该库的框架前景层（胶带＋斜线＋右侧三行文字）：
// 命中缓存直接复用；未命中现画并入库。无字渲染（titleText 为空）的
// 前景就是固定 staticFG，不占按库缓存。
func (fr *FileRenderer) collageForeground(owner, titleText string) *image.RGBA {
	base := fr.collageLayerBase()
	if titleText == "" {
		return base.staticFG
	}
	key, end := fr.collageFrameKeyFor(owner, titleText)
	cache := fr.frameCache()
	if img := cache.get(key); img != nil {
		return img
	}
	fg := image.NewRGBA(image.Rect(0, 0, CanvasW, CanvasH))
	draw.Draw(fg, fg.Bounds(), base.staticFG, image.Point{}, draw.Src)
	drawCollageTextBlock(fg, fr.fonts, key.cx, titleText, key.word, end)
	return cache.put(key, fg)
}

// composeCollage 合成拼贴封面的画布：缓存底拷贝 → hero 经 photoMask
// 贴入 1080×1080 取景（anchor 0.42）→ 叠加框架前景层。
func (fr *FileRenderer) composeCollage(hero image.Image, owner, titleText string) *image.RGBA {
	base := fr.collageLayerBase()
	canvas := image.NewRGBA(image.Rect(0, 0, CanvasW, CanvasH))
	draw.Draw(canvas, canvas.Bounds(), base.underlay, image.Point{}, draw.Src)
	fitted := coverFit(toOpaque(hero), 1080, 1080, 0.42)
	draw.DrawMask(canvas, canvas.Bounds(), fitted, image.Point{}, base.photoMask, image.Point{}, draw.Over)
	draw.Draw(canvas, canvas.Bounds(), fr.collageForeground(owner, titleText), image.Point{}, draw.Over)
	return canvas
}
