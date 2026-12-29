<template>
  <div
    ref="rootEl"
    class="wp-root"
    :class="[`wp-cue-${subtitleFontSize}`, { 'wp-idle-cursor': phase === 'playing' && !controlsVisible && !locked, 'wp-bar-on': phase === 'playing' && controlsVisible && !locked, 'wp-sheet-open': anySheetOpen }]"
    :data-pipeline="pipelineKind"
    :data-seek-guard="seekGuardState"
    :data-remux-fail="remuxFailReason"
    @mousemove="onRootMouseMove"
    @touchstart.passive="onRootTouchStart"
    @pointerdown="onRootPointerDown"
    @pointermove="handleGestureMove"
    @pointerup="handleGestureUp"
    @pointercancel="handleGestureCancel"
  >
    <!-- 画面舞台：尺寸=实际画面框（按视频宽高比 contain 居中），
         不是整个视口。字幕叠层（主/副）与软解 ASS 字幕层都以舞台为框，
         竖屏 letterbox 时字幕贴画面底部，不再沉到黑边最下方
         （2026-12-12 真机截图：字幕贴视口底边被控制栏遮半截）。 -->
    <div ref="stageEl" class="wp-stage" :style="stageStyle">
    <video
      ref="videoEl"
      v-show="!softActive"
      class="wp-video"
      playsinline
      preload="auto"
      :poster="phase === 'idle' || phase === 'preparing' ? backdropSrc : ''"
      @click="onVideoTap"
      @loadedmetadata="onLoadedMetadata"
      @canplay="onCanPlay"
      @waiting="onVideoWaiting"
      @playing="onVideoPlaying"
      @timeupdate="onTimeUpdate"
      @play="onPlayEvent"
      @pause="onPauseEvent"
      @ended="onEnded"
      @error="onVideoError"
      @seeking="onNativeSeeking"
      @seeked="onNativeSeeked"
      @volumechange="onVolumeChange"
    />

    <!-- 软解画布：浏览器硬解失败且开关开时，AVPlayer 在此渲染（canvas），
         原生 video 隐藏。点一下切换控制层显隐，口径同原生 video 点按。 -->
    <div v-show="softActive" ref="softEl" class="wp-soft" @click="onSoftTap" />

    <!-- 弹幕层（站内 + 外部源合并）：站点开关开 + 用户弹幕开关开时渲染，
         原生与软解路径都渲染（软解画布在下层，弹幕层叠其上）。
         弹幕按时间窗分片拉取、到点从右向左飘过，样式（区域/透明度/
         字号/密度/速度/偏移）服从弹幕设置弹层。 -->
    <div
      v-if="danmakuSiteOn && danmaku.enabled"
      class="wp-dm-layer"
      :class="danmaku.area"
      aria-hidden="true"
    >
      <span
        v-for="f in flying"
        :key="f.key"
        class="wp-dm-item"
        :style="{
          top: `${f.topPx}px`,
          animationDuration: `${f.duration}s`,
          fontSize: `${f.sizePx}px`,
          opacity: danmaku.opacity / 100,
        }"
      >{{ f.text }}</span>
    </div>
    <!-- 手势模拟亮度蒙层（App 质感线 3）：竖滑左半屏调的是这层纯黑蒙层的
         opacity（0–0.7），放在弹幕之上、字幕层之下，纯 opacity 变化不重排画面 -->
    <div class="wp-dim" :style="{ opacity: dimOpacity }" aria-hidden="true" />
    <!-- 字幕叠层（原生路，2026-12-14 双字幕细节）：主/副两条文本各
         一层，按 currentTime 显示；原生 <video> 的 <track> 一次只能
         渲染一条、字号/位置也控制不了，所以原生路改由本层自绘（见
         utils/subtitleCues 与 loadSubtitleCues）。软解路（AVPlayer）
         自带双轨 ASS 渲染，这两层不出现。 -->
    <div v-if="sub1Text || sub2Text" class="wp-subs" :style="subsStyle" aria-hidden="true">
      <div v-if="sub2Text" class="wp-sub2">{{ sub2Text }}</div>
      <div v-if="sub1Text" class="wp-sub1">{{ sub1Text }}</div>
    </div>
    </div>

    <!-- 顶部栏：返回钮 + 标题 + 一起看（2026-12-11 一律学友站）：
         标题只在播放中出现（返回是 Ø43 玻璃圆钮、标题 14px 白字并列
         于钮右，剧集为「剧名 S1E1 · 集名」、电影为片名，单行截断）；
         未开始/准备态退回「← 返回」文字胶囊、无标题。 -->
    <header v-show="chromeVisible" class="wp-top">
      <div class="wp-top-left">
        <button
          type="button"
          class="wp-back"
          :aria-label="phase === 'playing' ? '退出播放' : '返回'"
          @click="goBack"
        >
          <ChevronLeft :size="19" class="wp-back-icon" />
          <span class="wp-back-text">{{ phase === 'playing' ? '退出播放' : '返回' }}</span>
        </button>
        <span v-if="hasTopTitle" class="wp-top-title">{{ displayTitle }}</span>
      </div>
      <button
        type="button"
        class="wp-together"
        :class="{ on: wtInRoom }"
        @click="onTogether"
      >
        <Users :size="15" />
        <span>一起看</span>
        <span v-if="wtInRoom" class="wp-together-count">{{ wtMembers.length }} 人</span>
      </button>
    </header>

    <!-- 播放信息叠显（差距 #17）：设置里打开后，原键值信息以小字叠在
         画面左上（顶栏下方），关掉即隐藏；内容随播放进度/倍速实时更新 -->
    <dl v-if="infoVisible" class="wp-info-overlay" aria-hidden="true">
      <div v-for="line in infoLines" :key="line.label" class="wp-info-line">
        <dt>{{ line.label }}</dt>
        <dd>{{ line.value }}</dd>
      </div>
    </dl>

    <!-- 续播选择遮罩（2026-12-14 四项细节 #1）：进页有未看完的进度时，
         在画面与中央选择层之间压一层薄暗罩，把「继续播放／从头播放」
         从海报里托出来；纯色透明层，不做模糊入场（防重影契约）。
         无续播点时不出现，保持原海报观感。 -->
    <div
      v-if="phase === 'idle' && resumeSeconds > 5"
      class="wp-resume-scrim"
      aria-hidden="true"
    />

    <!-- 未开始：中央开始键 -->
    <div v-if="phase === 'idle'" class="wp-center">
      <!-- 桌面端：大圆形彩虹环播放键（Check 批 C #17；直径 112px 为设计
           取值，报告未给参考圆键实测直径，不冒充实测值）。圆环内只放
           播放三角；下方文案沿用同一份“继续播放/开始播放”逻辑
           （resumeSeconds > 5 时为“继续播放”，否则“开始播放”，
           2026-12-11 友站 f_10s），“从头播放”仍为独立小钮，
           行为与状态机一律不动 -->
      <button type="button" class="wp-start-ring" @click="start(false)" :aria-label="resumeSeconds > 5 ? '继续播放' : '开始播放'">
        <span class="wp-start-core">
          <Play :size="44" class="wp-start-icon" />
        </span>
      </button>
      <span class="wp-start-label" aria-hidden="true">{{ resumeSeconds > 5 ? '继续播放' : '开始播放' }}</span>
      <p v-if="resumeSeconds > 5" class="wp-start-resume-desk">从 {{ formatClock(resumeSeconds) }} 继续</p>
      <button v-if="resumeSeconds > 5" type="button" class="wp-start-restart-text" @click="start(true)">从头播放</button>
      <!-- 移动端：上下双钮（友站 f_10s，2026-12-11 一律学友站）——
           上为彩虹边「继续播放/开始播放」胶囊（157×46），下为深色
           「从头播放」胶囊（119×42），取代旧的横向分段胶囊 -->
      <div class="wp-start-stack">
        <div class="wp-start-pill">
          <button type="button" class="wp-start-main" @click="start(false)">
            <Play :size="19" class="wp-start-icon" />
            <span>{{ resumeSeconds > 5 ? '继续播放' : '开始播放' }}</span>
          </button>
        </div>
        <p v-if="resumeSeconds > 5" class="wp-start-resume">从 {{ formatClock(resumeSeconds) }} 继续</p>
        <button v-if="resumeSeconds > 5" type="button" class="wp-start-restart" @click="start(true)">
          <RotateCcw :size="16" />
          <span>从头播放</span>
        </button>
      </div>
    </div>

    <!-- 左下元信息（未开始/准备态） -->
    <div v-if="phase === 'idle' || phase === 'preparing'" class="wp-meta">
      <p v-if="episodeLine" class="wp-meta-ep">{{ episodeLine }}</p>
      <h1 class="wp-meta-title">{{ item?.Name || displayTitle }}</h1>
    </div>

    <!-- 右下规格（未开始/准备态）：版本规格行 + chip + 码率，照录屏右下角 -->
    <div
      v-if="(phase === 'idle' || phase === 'preparing') && specChips.length"
      class="wp-spec"
    >
      <p class="wp-spec-head">{{ specHeadline }}</p>
      <div class="wp-chips wp-chips-r">
        <span v-for="c in specChips" :key="c" class="wp-chip">{{ c }}</span>
      </div>
      <p v-if="bitrateText" class="wp-spec-bit">{{ bitrateText }}</p>
    </div>

    <!-- 准备态中央卡（照友站：居中状态卡，首行＋状态行＋恒定末行，
         无副行、无进度条；文案序列见 utils/prepStatus.ts） -->
    <div v-if="phase === 'preparing'" class="wp-prep-wrap">
      <div class="wp-prep" role="status">
        <div class="wp-prep-head">
          <AxRingLoader :size="24" />
          <strong>准备播放</strong>
        </div>
        <p v-if="prepStatusText" class="wp-prep-step">{{ prepStatusText }}</p>
        <p class="wp-prep-hint">{{ PREP_DECODER_HINT }}</p>
      </div>
    </div>

    <!-- 跳转定位中（软解/原生共用一枚）：seek 在飞时的可见反馈
         （转圈＋文案）。旧行为拖完进度条后无转圈无提示，seek 卡
         住就永远冻结（2026-11-25 实测事故）；落定自动消失，判失
         败走错误页（软解见 onSeekFailed、原生见驱动 onSeekFailed）。 -->
    <div
      v-if="phase === 'playing' && (softSeeking || remuxSeeking || nativeSeeking)"
      class="wp-seeking"
      role="status"
      :title="seekGuardState"
      :aria-label="`正在定位（${seekGuardState}）`"
    >
      <AxRingLoader :size="18" />
      <span>正在定位</span>
      <span v-if="seekGuardShort" class="wp-seeking-state">{{ seekGuardShort }}</span>
    </div>

    <!-- 缓冲转圈（友站加载态 14–18s 形态：白弧＋深色圆底，屏幕正中；
         只在播放中数据断流时亮，准备态由准备卡承担、seek 由
         「正在定位」承担，不叠加。软解路径无等价事件，未接线。）
         线 C：中央换成环形星点加载（渐隐弧线＋呼吸光环） -->
    <div
      v-if="phase === 'playing' && buffering && !softSeeking && !remuxSeeking && !nativeSeeking"
      class="wp-buffering"
      role="status"
      aria-label="正在缓冲"
    >
      <AxRingLoader :size="42" />
    </div>

    <!-- 诊断区（seek 取证轮）：seeking 时常驻在胶囊下方，错误页另有一块 -->
    <div v-if="diagVisible && phase === 'playing'" class="wp-diag" role="status">
      <p v-for="line in diagLines" :key="line">{{ line }}</p>
    </div>

    <!-- 播放中控制层 -->
    <template v-if="phase === 'playing'">
      <button
        v-show="controlsVisible || locked"
        type="button"
        class="wp-lock"
        :aria-label="locked ? '解锁' : '锁定'"
        @click.stop="toggleLock"
      >
        <LockOpen v-if="locked" :size="17" />
        <Lock v-else-if="controlsVisible" :size="17" />
      </button>

      <div v-show="controlsVisible && !locked" ref="barEl" class="wp-bar">
        <div class="wp-bar-progress">
          <span class="wp-time">{{ formatClock(currentTime) }}</span>
          <!-- 章节分段（2026-12-14 四项细节 #2）：真实 Chapters 节点在
               轨道上画竖向刻度；悬停/拖动时提示当前分段章节名与时刻。
               后端没下发章节时刻度与提示都不渲染（平滑进度条）。 -->
          <div
            class="wp-progress-wrap"
            :class="{
              'is-hover': hoverPct !== null && !wtGuestLocked,
              'is-drag': (seeking || seekDragging) && !wtGuestLocked,
              'is-disabled': wtGuestLocked,
            }"
            @mousemove="onProgressHover"
            @mouseleave="onProgressLeave"
          >
            <!-- 线 C：自绘轨道层（4px 细轨，悬停/拖动平滑加厚到 7px）＋自绘滑块圆点
                 （悬停 1.3×、拖动 1.65× 弹性放大＋柔光，松手阻尼收回）。
                 原生 range 只留命中/键盘作用（滑块与轨道透明，行为与旧版完全一致） -->
            <span class="wp-track" aria-hidden="true">
              <span class="wp-track__fill" :style="{ transform: `scaleX(${progressRatio})` }"></span>
            </span>
            <span class="wp-thumb" :style="{ left: `${progressPct}%` }" aria-hidden="true"></span>
            <input
              class="wp-progress"
              type="range"
              min="0"
              max="1000"
              step="1"
              :value="progressPermille"
              :disabled="wtGuestLocked"
              aria-label="播放进度"
              :aria-valuetext="chapterAriaText"
              @input="onSeekInput"
              @change="onSeekCommit"
              @pointerdown="onSeekGrab"
              @pointerup="onSeekRelease"
              @pointercancel="onSeekRelease"
              @blur="onSeekRelease"
            />
            <span
              v-for="tick in chapterTicks"
              :key="tick.left"
              class="wp-chap-tick"
              :style="{ left: tick.left }"
              aria-hidden="true"
            />
            <!-- 悬停/拖动气泡：有章节时是「章节名＋时刻」，无章节时是时刻码；
                 柔和浮现跟随，松手阻尼收回（Transition 离场） -->
            <Transition name="wp-bubble">
              <span v-if="chapterTip" class="wp-chap-tip" :style="{ left: chapterTip.left }" aria-hidden="true">
                <strong class="wp-chap-tip-title">{{ chapterTip.title }}</strong>
                <span class="wp-chap-tip-at">{{ chapterTip.at }}</span>
              </span>
            </Transition>
            <Transition name="wp-bubble">
              <span
                v-if="timeTip"
                class="wp-seek-bubble"
                :style="{ left: timeTip.left }"
                aria-hidden="true"
              >{{ timeTip.at }}</span>
            </Transition>
          </div>
          <span class="wp-time">{{ formatClock(duration) }}</span>
        </div>
        <!-- 控制行（2026-12-14 对齐友站；2026-12-21 手机端收拢为单排）：
             主组：后退 10 秒 / 播放(空格) / 前进 10 秒；
             工具组：选集 / 弹幕(D) / 字幕(C) / 静音(M) /
             播放设置 / 全屏(F)。桌面同一行左右分列、9 钮齐全；手机
             （≤767px）同一行均分 7 个核心钮，选集与静音（wp-bar-hide-m）
             收起——选集在设置面板内，静音移到设置面板「播放」段的开关。 -->
        <div class="wp-bar-row">
          <div class="wp-bar-group wp-bar-group--transport">
            <button
              type="button"
              class="wp-icon"
              aria-label="后退 10 秒"
              data-tip="后退 10 秒（←）"
              @click="seekBy(-10)"
            >
              <span class="wp-skip">
                <RotateCcw :size="20" />
                <span class="wp-skip-num">10</span>
              </span>
            </button>
            <button
              type="button"
              class="wp-icon wp-icon--play"
              :class="{ 'wp-icon--locked': wtGuestLocked }"
              :aria-label="isPaused ? '播放' : '暂停'"
              :data-tip="isPaused ? '播放（空格）' : '暂停（空格）'"
              @click="togglePlay"
            >
              <Play v-if="isPaused" :size="21" />
              <Pause v-else :size="21" />
            </button>
            <button
              type="button"
              class="wp-icon"
              aria-label="前进 10 秒"
              data-tip="前进 10 秒（→）"
              @click="seekBy(10)"
            >
              <span class="wp-skip">
                <RotateCw :size="20" />
                <span class="wp-skip-num">10</span>
              </span>
            </button>
          </div>
          <div class="wp-bar-group wp-bar-group--tools">
            <!-- 选集（仅剧集；电影不渲染）：直接打开设置的选集子页，
                 保留当前播放进度，无需退详情页 -->
            <button
              v-if="episodes.length > 1"
              type="button"
              class="wp-icon wp-bar-hide-m"
              :class="{ on: settingsOpen && settingsView === 'episodes' }"
              aria-label="选集"
              data-tip="选集"
              @click="openSettings('episodes')"
            >
              <ListVideo :size="18" />
            </button>
            <button
              v-if="danmakuSiteOn"
              type="button"
              class="wp-icon wp-danmaku-btn"
              :class="{ off: !danmaku.enabled, on: danmakuOpen }"
              aria-label="弹幕设置"
              data-tip="弹幕设置（D）"
              @click="openDanmaku"
            >
              <span class="wp-danmaku-txt">D</span>
            </button>
            <button
              type="button"
              class="wp-icon"
              :class="{ on: subtitleOpen }"
              aria-label="字幕"
              data-tip="字幕与双轨（C）"
              @click="openSubtitles"
            >
              <Captions :size="18" />
            </button>
            <!-- 音量（线 C）：静音钮保持原 class（wp-icon wp-bar-hide-m，手机收起）；
                 桌面紧跟一条自绘音量条（悬停/拖动轨道加厚＋圆点弹性＋百分比气泡），
                 整组 .wp-vol 在手机 ≤767px 一并收起，软解模式禁用（明说用系统音量） -->
            <span class="wp-vol">
              <button
                type="button"
                class="wp-icon wp-bar-hide-m"
                :aria-label="muted ? '取消静音' : '静音'"
                :data-tip="muted ? '取消静音（M）' : '静音（M）'"
                @click="toggleMute"
              >
                <VolumeX v-if="muted" :size="18" />
                <Volume2 v-else :size="18" />
              </button>
              <span
                class="wp-vol-slider"
                :class="{ 'is-drag': volDragging, 'is-muted': muted, 'is-off': softActive }"
              >
                <span class="wp-vol-rail">
                  <span class="wp-vol-track" aria-hidden="true">
                    <span
                      class="wp-vol-fill"
                      :style="{ transform: `scaleX(${displayVolume})` }"
                    ></span>
                  </span>
                  <span
                    class="wp-vol-thumb"
                    :style="{ left: `${displayVolumePct}%` }"
                    aria-hidden="true"
                  ></span>
                  <input
                    class="wp-vol-input"
                    type="range"
                    min="0"
                    max="100"
                    step="1"
                    :value="displayVolumePct"
                    :disabled="softActive"
                    aria-label="音量"
                    :aria-valuetext="`${displayVolumePct}%`"
                    @input="onVolumeInput"
                    @pointerdown="onVolGrab"
                    @pointerup="onVolRelease"
                    @pointercancel="onVolRelease"
                    @blur="onVolRelease"
                  />
                  <span
                    class="wp-vol-bubble"
                    :style="{ left: volBubbleLeft }"
                    aria-hidden="true"
                  >{{ displayVolumePct }}%</span>
                </span>
              </span>
            </span>
            <button
              type="button"
              class="wp-icon"
              :class="{ on: settingsOpen && settingsView === 'main' }"
              aria-label="播放设置"
              data-tip="播放设置"
              @click="openSettings('main')"
            >
              <Settings :size="18" />
            </button>
            <button
              type="button"
              class="wp-icon"
              :class="{ on: immersive }"
              :aria-label="immersive ? '退出全屏' : fullscreenLabel"
              :data-tip="immersive ? '退出全屏（F）' : `${fullscreenLabel}（F）`"
              @click="toggleFullscreen"
            >
              <Minimize v-if="immersive" :size="18" />
              <Maximize v-else :size="18" />
            </button>
          </div>
        </div>
      </div>
    </template>

    <!-- 手机端手势反馈层（App 质感线 3）：双击涟漪（纯 transform/opacity）
         与横滑 / 竖滑 / 长按倍速共用的中央轻 HUD；不挡事件、不扰控制层 -->
    <span
      v-if="gestureRipple"
      :key="gestureRipple.key"
      class="wp-ripple"
      :style="{ left: gestureRipple.left, top: gestureRipple.top }"
      aria-hidden="true"
    >
      <span class="wp-ripple-disc">
        <RotateCcw v-if="gestureRipple.kind === 'back'" :size="26" />
        <RotateCw v-else-if="gestureRipple.kind === 'forward'" :size="26" />
        <Play v-else-if="gestureRipple.kind === 'play'" :size="26" />
        <Pause v-else :size="26" />
      </span>
      <span class="wp-ripple-text">{{ gestureRipple.text }}</span>
    </span>
    <Transition name="wp-hud">
      <div v-if="gestureHud" class="wp-hud" aria-hidden="true">
        <span v-if="gestureHud.label" class="wp-hud-label">{{ gestureHud.label }}</span>
        <strong class="wp-hud-main">{{ gestureHud.main }}</strong>
        <span v-if="gestureHud.sub" class="wp-hud-sub">{{ gestureHud.sub }}</span>
        <span v-if="gestureHud.fill !== null" class="wp-hud-bar" aria-hidden="true">
          <span class="wp-hud-fill" :style="{ transform: `scaleX(${gestureHud.fill})` }" />
        </span>
      </div>
    </Transition>

    <!-- 不支持 / 出错 -->
    <div v-if="phase === 'unsupported' || phase === 'error'" class="wp-notice">
      <TriangleAlert :size="30" class="wp-notice-icon" />
      <h2>{{ noticeTitle }}</h2>
      <p>{{ noticeText }}</p>
      <p v-if="phase === 'error' && seekGuardState.startsWith('failed')" class="wp-notice-sub">
        看门狗状态：{{ seekGuardState }}
      </p>
      <div v-if="phase === 'error'" class="wp-diag wp-diag--inline" role="status">
        <p v-for="line in diagLines" :key="line">{{ line }}</p>
      </div>
      <p v-if="phase === 'unsupported' && softFailReason" class="wp-notice-sub">
        软解也没能启动：{{ softFailReason }}
      </p>
      <div class="wp-notice-actions">
        <button
          v-if="phase === 'unsupported' && decodeAlt"
          type="button"
          class="wp-notice-btn wp-notice-primary"
          @click="switchToAlt"
        >
          换到能播的版本
        </button>
        <button
          v-if="phase === 'unsupported' && decodeAlt"
          type="button"
          class="wp-notice-btn"
          @click="goBack"
        >
          返回详情
        </button>
        <button
          v-else
          type="button"
          class="wp-notice-btn wp-notice-primary"
          @click="goBack"
        >
          返回详情
        </button>
        <button v-if="phase === 'error'" type="button" class="wp-notice-btn" @click="retry">再试一次</button>
      </div>
    </div>

    <!-- 轻提示 -->
    <Transition name="wp-toast">
      <p v-if="toast" class="wp-toast">{{ toast }}</p>
    </Transition>

    <!-- 软解音频被拦住时的常驻恢复钮：toast 2.6 秒就消失，用户极
         易错过——此钮一直守到上下文真的 running 或首声到来；点按
         即手势内解锁（根节点点按同样会补解锁）。2026-12-11 真机：
         钮也守“管线没出声”（渲染帧计数为 0 超阈值），因为静音开
         关开着时上下文是 running、旧钮永远不亮。 -->
    <button
      v-if="audioBlocked && softActive && (phase === 'playing' || phase === 'preparing')"
      type="button"
      class="wp-audio-blocked"
      @click="onAudioBlockedTap"
    >
      没声音？点一下恢复声音
      <span class="wp-audio-blocked-sub">点了还没声，也看看手机侧边的静音开关</span>
    </button>

    <PlayerDanmakuSheet
      :open="danmakuOpen"
      :settings="danmaku"
      @update:open="danmakuOpen = $event"
      @update:settings="onDanmakuSettings"
    />
    <PlayerSubtitleSheet
      :open="subtitleOpen"
      :tracks="sheetSubtitleTracks"
      :primary="primarySub"
      :secondary="secondarySub"
      :delay-ms="subtitleDelayMs"
      :font-size="subtitleFontSize"
      @update:open="subtitleOpen = $event"
      @update:primary="onPrimarySub"
      @update:secondary="onSecondarySub"
      @update:delay-ms="onSubtitleDelay"
      @update:font-size="onSubtitleFontSize"
    />
    <PlayerTogetherSheet
      :open="togetherOpen"
      :in-room="wtInRoom"
      :is-host="wtIsHost"
      :code="wtCode"
      :invite-link="wtInviteLink"
      :members="wtMembers"
      :self-id="selfUserId"
      :busy="wtBusy"
      :error="wtError"
      :join-code="wtJoinCode"
      :sync-params="wtSyncParams"
      @update:open="togetherOpen = $event"
      @apply-sync-params="onApplyWtSyncParams"
      @create="wt.createRoom(itemId)"
      @join="wt.joinRoom(wtJoinCode)"
      @leave="onWtLeave"
      @dissolve="onWtDissolve"
    />
    <PlayerSettingsSheet
      :open="settingsOpen"
      :initial-view="settingsView"
      :sources="sourceOptions"
      :current-source-id="currentSource?.Id || ''"
      :episodes="episodeOptions"
      :current-episode-id="item?.Id || ''"
      :rate="rate"
      :info-visible="infoVisible"
      :auto-play-next="autoPlayNext"
      :micro-rate-match="microRateMatch"
      :pip-supported="pipSupported"
      :muted="muted"
      @update:open="settingsOpen = $event"
      @update:view="settingsView = $event"
      @update:rate="onRate"
      @update:info-visible="onInfoVisible"
      @update:auto-play-next="onAutoPlayNext"
      @update:micro-rate-match="onMicroRateMatch"
      @select-source="onSelectSource"
      @select-episode="onSelectEpisode"
      @screenshot="onScreenshot"
      @pip="onPip"
      @toggle-mute="toggleMute"
    />
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  Captions,
  ChevronLeft,
  ListVideo,
  Lock,
  LockOpen,
  Maximize,
  Minimize,
  Pause,
  Play,
  RotateCcw,
  RotateCw,
  Settings,
  TriangleAlert,
  Users,
  Volume2,
  VolumeX,
} from 'lucide-vue-next'
import {
  embyApi,
  backdropUrl,
  ticksToSeconds,
  type EmbyItem,
  type EmbyMediaSource,
} from '@/api/emby'
import {
  fetchPlaybackInfo,
  fetchStreamRanges,
  type PlaybackInfoResult,
} from '@/api/webPlayer'
import {
  fetchDanmakuWindow,
  type DanmakuItem,
} from '@/api/danmaku'
import {
  danmakuMetrics,
  estimateTextWidthPx,
  laneHeadwaySeconds,
  pickLane,
  type DanmakuMetrics,
} from '@/utils/danmakuLayout'
import {
  DANMAKU_CHUNK_SECONDS,
  DANMAKU_PENDING_RETRY_MS,
  danmakuPendingShouldRetry,
  danmakuSpawnIndexAfter,
  danmakuWindowsNeeded,
} from '@/utils/danmakuWindow'
import { validatePlayLine } from '@/composables/usePlayLines'
import {
  isVideoTranscodeable,
  normalizeVideoCodec,
  probeDecode,
  probeDecodeSync,
  type DecodeVerdict,
} from '@/utils/decodeSupport'
import {
  canPlayHlsNatively,
  findAudioTranscodeAlt,
  isHlsUrl,
} from '@/utils/audioTranscode'
import { detectDevice } from '@/utils/deviceDetect'
import { defineAsyncComponentWithChunkRecovery } from '@/utils/chunkRecovery'
import {
  audioFramesMissing,
  createSoftPlayer,
  ensurePlaybackAudioSession,
  fetchSoftDecodeEnabled,
  humanizeSoftError,
  pickSoftRelayUrl,
  preloadSoftPlayerClass,
  prewarmSoftAudioContext,
  probeMseSeekSupport,
  probeSoftMseSupport,
  shouldMseSeekRoute,
  shouldSoftDecode,
  shouldSoftDecodeForce,
  soft4kBlockMessage,
  softAudioContextState,
  softAudioWorkletRegistered,
  softDecodePipelineDecision,
  softDecodeResolutionGate,
  softPlayerClassLoadError,
  softPlayerClassLoadState,
  SOFTDECODE_MSE_ENABLED,
  type SoftPlayerHandle,
  type SoftSubtitleTrack,
} from '@/utils/softDecode'
import {
  createNativeSeekDriver,
  type NativeSeekDriver,
} from '@/utils/nativeSeek'
import { LateRecoveryWatcher } from '@/utils/lateRecovery'
import {
  RISKY_CONTAINERS,
  decidePlayRoute,
  shouldRetrySoftOnNativeStall,
} from '@/utils/playRoute'
import {
  canRemuxLossless,
  detectRemuxCaps,
  fetchRemuxEnabled,
} from '@/utils/remuxSupport'
import {
  createMseRemuxPlayer,
  type MseRemuxHandle,
} from '@/utils/mseRemuxPlayer'
import {
  remuxFailDiagLine,
  summarizeRemuxFailure,
  type RemuxFailStage,
} from '@/utils/remuxDiag'
import { playerErrorText } from '@/utils/playerErrorText'
import {
  nextSeekRecovery,
  shouldIssueResumeSeek,
  type SeekRecoveryStage,
} from '@/utils/seekRecovery'
import {
  FrameSyncTracker,
  judgeDivisibility,
  measureDisplayRefreshRate,
  microRateFactor,
  supportsRVFC,
  type VideoFrameMetadata,
} from '@/utils/frameSync'
import {
  formatRangeEntry,
  formatTimeRanges,
  networkStateLabel,
  readyStateLabel,
  streamSignFromUrl,
  videoErrorLabel,
  type StreamRangeEntry,
  type StreamSign,
} from '@/utils/videoDiag'
import { prepStatusText as prepStatusTextFor, PREP_DECODER_HINT } from '@/utils/prepStatus'
import {
  chapterAt,
  chapterSegments,
  chapterTickOffsets,
} from '@/utils/chapters'
import { clearPlayResume } from '@/utils/playResume'
import {
  resolveSpecSource,
  resolutionLabel,
  specChipsOf,
  specHeadlineOf,
  streamsOf,
  videoStreamOf,
} from '@/utils/playerSpec'
import {
  failCopyFor,
  fetchPlayStatus,
  type PlayStatus,
} from '@/api/playStatus'
import { pickEpisodeForPlayback, sortEpisodes } from '@/utils/episodePick'
import {
  PLAYBACK_INFO_MAX_RETRIES,
  isTransientPlaybackError,
  playbackRetryDelayMs,
} from '@/utils/playbackRetry'
import type { DanmakuSettings } from '@/components/player/PlayerDanmakuSheet.vue'
import AxRingLoader from '@/components/ax/AxRingLoader.vue'
import type { SubtitleTrackOption } from '@/components/player/PlayerSubtitleSheet.vue'
import type {
  EpisodeOption,
  InfoLine,
  SourceOption,
} from '@/components/player/PlayerSettingsSheet.vue'
import { usePlaybackReport } from '@/composables/player/usePlaybackReport'
import { usePlayerSubtitles } from '@/composables/player/usePlayerSubtitles'
import { usePlayerVolumeFullscreen } from '@/composables/player/usePlayerVolumeFullscreen'
import { usePlayerGestures } from '@/composables/player/usePlayerGestures'

// 四个播放器弹层异步加载（F2 弹层异步化）：四张弹层（含 PlayerSheet 外壳）
// 的 JS+CSS 占本视图旧 chunk 近四成，拆成独立异步分包后播放器本体 chunk 不再
// 携带它们。模板绑定、props/events 与常驻挂载（open prop 控制显隐、不 v-if
// 销毁，重开逻辑与拆前一致）口径不变；四个异步壳在播放器挂载时就开始拉各自
// 分包（不点开也在后台就绪），所以点开仍即时、首次打开也有完整入场动效。
// 声明一律走 defineAsyncComponentWithChunkRecovery（照 RootView 定版口径：
// 加载失败重试一次、仍失败交 chunk 统一恢复），裸 loader 失败会静默渲染空，
// 部署换包后弹层点开一片空白且无恢复（守卫 check_chunk_recovery.py 钉住）。
const PlayerDanmakuSheet = defineAsyncComponentWithChunkRecovery(
  () => import('@/components/player/PlayerDanmakuSheet.vue'),
)
const PlayerSubtitleSheet = defineAsyncComponentWithChunkRecovery(
  () => import('@/components/player/PlayerSubtitleSheet.vue'),
)
const PlayerSettingsSheet = defineAsyncComponentWithChunkRecovery(
  () => import('@/components/player/PlayerSettingsSheet.vue'),
)
const PlayerTogetherSheet = defineAsyncComponentWithChunkRecovery(
  () => import('@/components/player/PlayerTogetherSheet.vue'),
)
import {
  useWatchTogether,
  type WtSnapshot,
  type WtState,
} from '@/composables/useWatchTogether'
import {
  decideWtDrift,
  loadWtSyncParams,
  saveWtSyncParams,
  wtTargetPosition,
  type WtSyncParams,
} from '@/utils/wtSyncParams'
import { useUserStore } from '@/stores/user'
import {
  loadLocalPlayerPrefs,
  saveLocalPlayerPrefs,
  schedulePushPlayerPrefs,
  syncPlayerPrefsFromServer,
  type PlayerPrefs,
} from '@/api/playerPrefs'

type Phase = 'loading' | 'idle' | 'preparing' | 'playing' | 'unsupported' | 'error'


// 弹幕设置默认值：必须声明在 danmaku ref（loadDanmaku 调用点）之前，
// 放函数体外靠后会 TDZ（loadDanmaku 在 setup 前段就被调用）。
const DANMAKU_DEFAULTS: DanmakuSettings = {
  enabled: true,
  // 默认区域“半屏”（画面上半部）：弹幕不压底部字幕与控制条；
  // 设置里可选更克制的「顶部 1/3」或铺满（仍避开字幕带）
  area: 'half',
  // 默认透明度 80%：看得见字，又不糊住画面主体（2026-12-14 弹幕优化）
  opacity: 80,
  fontSize: 'medium',
  density: 'standard',
  speed: 'standard',
  offsetSeconds: 0,
}
function withDanmakuDefaults(p?: Partial<DanmakuSettings> | null): DanmakuSettings {
  return { ...DANMAKU_DEFAULTS, ...(p ?? {}) }
}

const route = useRoute()
const router = useRouter()
const videoEl = ref<HTMLVideoElement | null>(null)
/** 画面舞台节点：弹幕轨道数/字号按它的实际高度算（竖屏手机画面
 * 只有两百多像素高，按固定 12 条轨道会糊成一团） */
const stageEl = ref<HTMLElement | null>(null)
const stageBox = ref({ w: 0, h: 0 })
/** 舞台顶边距根节点顶的布局距离（判断画面是否顶到顶栏带） */
const stageTop = ref(0)
/** 舞台底边距根节点顶的布局距离、控制条顶边距根节点顶的距离：
 * 用 offsetTop/offsetHeight（布局坐标，不受外部 transform 影响）算
 * 字幕让位；getBoundingClientRect 会被祖先的缩放/变换改写，布局
 * 坐标才是稳定的量尺。 */
const stageBottomRel = ref(0)
const stageHeight = ref(0)
/** 控制条节点与实测布局位置（字幕让位用）：v-show 隐藏时保留上次值 */
const barEl = ref<HTMLElement | null>(null)
const barTopRel = ref(0)
const barHeight = ref(0)
let stageObserver: ResizeObserver | null = null
/** 量一次舞台/控制条几何：窗口变化、控制条显隐、进入横屏后都要重算 */
function measureLayout(): void {
  const root = rootEl.value
  if (root) rootBox.value = { w: root.offsetWidth, h: root.offsetHeight }
  const stage = stageEl.value
  if (stage) {
    stageBox.value = { w: stage.offsetWidth, h: stage.offsetHeight }
    stageTop.value = stage.offsetTop
    stageBottomRel.value = stage.offsetTop + stage.offsetHeight
    stageHeight.value = stage.offsetHeight
  }
  const bar = barEl.value
  if (bar && bar.offsetParent !== null) {
    barTopRel.value = bar.offsetTop
    barHeight.value = bar.offsetHeight
  }
}
/** 播放器根节点（.wp-root）：全屏 API 的目标——整页（含控制层与
 * 字幕叠层）进全屏，不是只把 <video> 放大到浏览器视口 */
const rootEl = ref<HTMLElement | null>(null)

const phase = ref<Phase>('loading')
const item = ref<EmbyItem | null>(null)
const playbackInfo = ref<PlaybackInfoResult | null>(null)
const currentSource = ref<EmbyMediaSource | null>(null)
/** 实际画面宽高比（loadedmetadata 实测优先，流信息 Width/Height
    兜底软解路）；舞台框按它 contain 居中，字幕贴画面底部。 */
const videoAspect = ref<number | null>(null)
/** 播放器根节点实测尺寸：画面框按它算（不用 vw/vh——手机上带地址栏
 * 的 100vh 与实际可视高度不一致，画面框会超出可见区域） */
const rootBox = ref({ w: 0, h: 0 })
const stageStyle = computed<Record<string, string>>(() => {
  let ar = videoAspect.value
  if (!ar) {
    const vs = currentSource.value?.MediaStreams?.find((m) => m.Type === 'Video')
    if (vs?.Width && vs?.Height) ar = vs.Width / vs.Height
  }
  // 宽高比直接拼进内联尺寸，不走 CSS 变量：--wp-ar 这类运行时
  // 注入令牌在样式表里无定义，设计令牌契约检查会判红（#325 CI）。
  if (!ar || !Number.isFinite(ar) || ar <= 0) return {}
  const rw = rootBox.value.w || window.innerWidth
  const rh = rootBox.value.h || window.innerHeight
  if (!rw || !rh) return {}
  const w = Math.min(rw, rh * ar)
  return { width: `${Math.round(w)}px`, height: `${Math.round(w / ar)}px` }
})
const episodes = ref<EmbyItem[]>([])
const prepStepIndex = ref(0)
const prepSlow = ref(false)
/** 准备卡慢文案的已接收字节：只来自播放器真实计数（libmedia
 * bufferReceiveBytes / Chromium webkit 解码字节），无源时为 null，
 * 文案不带数值，不编数（G-172） */
const prepReceivedBytes = ref<number | null>(null)
/** libmedia load() 已返回（容器分析完、等首帧）：准备卡阶段判定用 */
const softLoadDone = ref(false)
const noticeText = ref('')
/** 软解失败的人话原因（回落提示卡小字）：软解试过又失败时才有值，不许再静默吞掉 */
const softFailReason = ref('')
const toast = ref('')
// 解码探测结论（utils/decodeSupport）：当前版本浏览器解不了时，
// 提示卡走「解码」口径并给出能播的替代版本（decodeAlt）
const decodeVerdict = ref<DecodeVerdict | null>(null)
const decodeAlt = ref<EmbyMediaSource | null>(null)
const verdictCache = ref(new Map<string, DecodeVerdict>())
// 软解播放器（批 2）：浏览器硬解失败且开关开时启用，渲染在 .wp-soft
// 容器里（AVPlayer 自带 canvas）。softFailedFor 记最近一次软解失败的
// 版本 id——失败只回落提示卡一次，不许自动重试循环；用户点「再试一次」
// 才清掉它（retry 里）。
const softEl = ref<HTMLDivElement | null>(null)
const softHandle = ref<SoftPlayerHandle | null>(null)
/** L1 无损 remux（MSE）实例（Phase 1 灰度，开关关时恒为 null） */
const remuxHandle = ref<MseRemuxHandle | null>(null)
const remuxStarting = ref(false)
const remuxActive = computed(() => remuxHandle.value !== null || remuxStarting.value)
const remuxSeeking = ref(false)
/** 本版本 remux 起播/中途失败过：本次播放不再重试 remux，回落现有路径 */
const remuxFailedFor = ref('')
const remuxFailReason = ref('')
/** remux 回落阶段（start 起播 / mid 播放中 / stall 停滞看门狗）：诊断区与摘要用 */
let remuxFailStage: RemuxFailStage = 'start'
/** 本次 remux 尝试开始时刻（毫秒）：回落摘要的耗时从这里算 */
let remuxAttemptStartedAt = 0
let remuxAbort: AbortController | null = null
/** 软解起播中标记：构造 AVPlayer 前就得亮出容器——它按容器尺寸初始化
 * 渲染器，display:none（0×0）下建出来只会黑屏（2026-11-15 实证） */
const softStarting = ref(false)
const softActive = computed(() => softHandle.value !== null || softStarting.value)
/** 软解 seek 在飞（看门狗已武装、未落定）：模板据此显示「正在定位」，
 * 旧行为拖完进度条后无任何反馈、卡住就静默冻结（2026-11-25 实测） */
const softSeeking = ref(false)
/** 原生 <video> seek 在飞（原生看门狗已武装、未落定）：与
 * softSeeking 共用同一枚「正在定位」胶囊（第五轮：原生路径此前
 * 没有任何 seek 看门狗，冷段卡住就是静默冻结） */
const nativeSeeking = ref(false)
/** 播放中数据断流（原生 video 'waiting' 事件）：模板据此亮中央
 * 缓冲转圈（友站加载态形态，白弧＋深色圆底）；'playing'/
 * canplay/暂停/播完即灭。软解路径无等价事件，未接线。 */
const buffering = ref(false)
/** 原生 <video> 断流自动重连（2026-12-14 播放稳定化）：
 *  播放中「没有进度推进 + 仍在缓冲」持续 12 秒，或直接收到
 *  MEDIA_ERR_NETWORK 时，记下当前位置、重取一次 PlaybackInfo 拿
 *  新直链，在原进度续播；一次会话最多自动重连 2 次（切集/换版本/
 *  手动重试才重置额度），避免弱网下无限重连。 */
const NATIVE_STALL_MS = 12000
const NATIVE_STALL_TICK_MS = 3000
const NATIVE_STALL_MAX_RECONNECTS = 2
let stallAttempts = 0
let stallWatchTimer: number | undefined
let stallProgressAt = 0
let stallLastTime = 0
let stallReconnecting = false
/** 看门狗状态串（写到 .wp-root 的 data-seek-guard）：复测直接读
 * DOM 即可定案看门狗走到了哪一步，不用打开控制台抓日志 */
const seekGuardState = ref('idle')
/** 「正在定位」胶囊里的看门狗短状态（第六轮可观测性）：云浏览器打不开开发者工具、data-seek-guard 属性读不到，复测只能看页面文字——把 phase/已前进/重试数写进胶囊可见文本，下轮复测直接读它定案。无 seek 时为空。 */
const seekGuardShort = computed(() => {
  const m =
    /^(seeking|confirming|complete|failed) target=[\d.]+s advanced=([\d.]+)s retries=(\d+)$/.exec(
      seekGuardState.value,
    )
  if (!m) return ''
  return `${m[1]} · +${Number(m[2]).toFixed(1)}s · 重试 ${m[3]}`
})

/** 播放页可见诊断区（seek 取证轮，2026-11-25，诊断报告 §4.1）：
 * 常驻文本行，seeking 胶囊下方与错误页各放一块；500ms 刷新一次
 * <video> 实况，流请求 Range 每 2 秒向服务端拉一次。纯展示，
 * 任何失败都静默，不改播放行为。 */
const diagLines = ref<string[]>([])
/** 首声时刻（毫秒时间戳）：wasm 软解首帧音频渲染时记下，写进
 * 诊断层；每次 playSource 开始时清零，切管线/重试后旧值不保留
 * （MSE 模式下 onFirstAudio 不触发，恒为 null，是正常形态）。 */
const firstAudioAt = ref<number | null>(null)
/** 软解音频被浏览器拦住（AudioContext suspended/interrupted）：
 * 2.6 秒 toast 一晃就过，用户极易错过、从此一路无声——改由常驻
 * 提示钮（点一下恢复声音）守着，直到上下文真的 running 或首声
 * 到来才撤。只在软解路径上用，原生 <video> 不走 AudioContext。 */
const audioBlocked = ref(false)
/** 播放器根节点点按解锁节流（毫秒）：任意点按都顺手补一次解锁，
 * 1 秒内只试一次，不许每点都调。 */
let lastRootUnlockAt = 0
/** wasm 软解“有画面没声音”守望（2026-12-11 真机复现：首声恒为
 *  —、上下文却 running、旧常驻钮只守被拦状态而永不亮）：起播后
 *  每秒读一次音频渲染帧计数，有音轨且计数为 0 超过阈值即亮常驻
 *  钮。MSE/原生音频走 <video>，不守。 */
let noAudioTimer: number | null = null
let wasmPlayingSinceMs: number | null = null
let noAudioHeard = false
function startNoAudioWatch(): void {
  stopNoAudioWatch()
  noAudioHeard = false
  noAudioTimer = window.setInterval(() => {
    if (phase.value !== 'playing' || softPipeline.value !== 'wasm') {
      wasmPlayingSinceMs = null
      return
    }
    const h = softHandle.value
    if (!h || !h.hasAudio()) return
    if (noAudioHeard) return
    if (wasmPlayingSinceMs === null) wasmPlayingSinceMs = Date.now()
    if (
      audioFramesMissing(h.audioStats().renderCount, Date.now() - wasmPlayingSinceMs)
    ) {
      audioBlocked.value = true
    }
  }, 1000)
}
function stopNoAudioWatch(): void {
  if (noAudioTimer !== null) window.clearInterval(noAudioTimer)
  noAudioTimer = null
  wasmPlayingSinceMs = null
}
const streamRanges = ref<StreamRangeEntry[]>([])
const streamSign = ref<StreamSign | null>(null)
let diagTimer: number | null = null
let diagLastRangesAt = 0
const diagVisible = computed(
  () =>
    (phase.value === 'playing' && (softSeeking.value || nativeSeeking.value)) ||
    phase.value === 'error',
)
/** 已选音频流的编码（Emby 流表按 Index 查；查不到只露 id，不编数） */
function selectedAudioCodec(streamId: number): string {
  if (streamId < 0) return ''
  const s = currentSource.value?.MediaStreams?.find(
    (m) => m.Type === 'Audio' && m.Index === streamId,
  )
  return s?.Codec || ''
}

/** 诊断区音频行：上下文状态、音频流（含编码）、解码/渲染帧数、
 *  worklet 注册状态。MSE 管线与原生音频走 <video>，不进这套仪表；
 *  渲染帧数是“管线真的出声没有”的硬判据（静音开关只静输出，不拦
 *  帧渲染——渲染 0 帧与“开关开着”是两层不同的无声）。 */
function audioDiagLine(): string {
  const h = softHandle.value
  if (!h) return '原生：音频走 <video>'
  if (softPipeline.value === 'mse') return 'MSE 管线：音频走 <video>'
  const ctxState = h.audioContextState() ?? '未建'
  const streamId = h.selectedAudioStreamId()
  const codec = selectedAudioCodec(streamId)
  const streamPart = streamId >= 0 ? `#${streamId}${codec ? ` ${codec}` : ''}` : '未选中'
  const stats = h.audioStats()
  const decodePart = stats.decodeCount === null ? '解码 —' : `解码 ${stats.decodeCount} 帧`
  const renderPart = stats.renderCount === null ? '渲染 —' : `渲染 ${stats.renderCount} 帧`
  const workletPart =
    stats.renderCount !== null && stats.renderCount > 0
      ? 'worklet 已渲染'
      : softAudioWorkletRegistered()
        ? 'worklet 已注册'
        : 'worklet 未知'
  return `上下文 ${ctxState} · 流 ${streamPart} · ${decodePart} · ${renderPart} · ${workletPart}`
}

function refreshDiag(): void {
  const v = videoEl.value
  if (!v) {
    diagLines.value = ['诊断：无 video 元素']
    return
  }
  // 软解在场时原生 <video> 是闲置的：时间读软解时钟（onTime 已
  // 同步到 currentTime），seeking 读软解看门狗状态；管线行标明
  // 走的是 MSE 还是 wasm（第十一轮复测截图确认用）。
  const softOn = !!softHandle.value
  const remuxOn = !!remuxHandle.value
  const clockSeconds = softOn ? currentTime.value : v.currentTime
  const clockSeeking = softOn ? softSeeking.value : remuxOn ? remuxSeeking.value : v.seeking
  const lines: string[] = [
    `管线：${softOn ? (softPipeline.value === 'mse' ? 'MSE软解' : 'wasm软解') : remuxOn ? 'L1 无损 remux（MSE）' : lastPipelineLabel.value}`,
    `错误：${videoErrorLabel(v.error)}`,
    `网络：${networkStateLabel(v.networkState)} / 就绪：${readyStateLabel(v.readyState)}`,
    `已缓冲：${formatTimeRanges(v.buffered)}`,
    `可定位：${formatTimeRanges(v.seekable)}`,
    `时间：${clockSeconds.toFixed(2)}s${clockSeeking ? '（seeking）' : ''}`,
    `首声：${firstAudioAt.value ? new Date(firstAudioAt.value).toLocaleTimeString('zh-CN', { hour12: false }) : '—'}`,
    `音频：${audioDiagLine()}`,
    frameSyncDiagLine(),
    `看门狗：${seekGuardState.value}`,
  ]
  // H1：remux 回落原因写进诊断区（线上 iPhone Safari 中途回落时不再黑盒）
  if (remuxFailReason.value) {
    lines.push(remuxFailDiagLine(remuxFailReason.value, remuxFailStage))
  }
  if (softPlayerClassLoadState() === 'failed') {
    lines.push(`类预加载：失败（${softPlayerClassLoadError() || '未知原因'}）`)
  }
  if (streamRanges.value.length) {
    lines.push('流请求（近 3 次，新在上）：')
    for (const e of [...streamRanges.value].reverse()) {
      lines.push(`  ${formatRangeEntry(e)}`)
    }
  } else {
    lines.push('流请求：—')
  }
  // 第九轮 late-recovery：错误页期间继续轻量观察 currentTime——
  // 复用诊断区 500ms 节奏，不另起轮询。元素其实已活（时间持续
  // 前进）时清除错误页回播放态，显示时间同步到真实位置。
  if (phase.value === 'error' && lateRecovery.observing) {
    if (lateRecovery.note(v.currentTime, !v.paused, nativePausedAt)) {
      currentTime.value = v.currentTime || 0
      phase.value = 'playing'
      seekGuardState.value = lateRecovery.recoveredStateString()
    }
  }
  diagLines.value = lines
}
async function refreshDiagRanges(): Promise<void> {
  const sg = streamSign.value
  if (!sg) return
  try {
    streamRanges.value = await fetchStreamRanges(sg.itemId, sg.exp, sg.sign)
  } catch {
    // 诊断拉不到不报错、不清旧值，下轮再试
  }
}
function startDiagTimer(): void {
  stopDiagTimer()
  refreshDiag()
  diagLastRangesAt = 0
  diagTimer = window.setInterval(() => {
    refreshDiag()
    const now = Date.now()
    if (now - diagLastRangesAt >= 2000) {
      diagLastRangesAt = now
      void refreshDiagRanges()
    }
  }, 500)
}
function stopDiagTimer(): void {
  if (diagTimer !== null) {
    window.clearInterval(diagTimer)
    diagTimer = null
  }
}

/** 失败后迟到恢复观察（第九轮 late-recovery）：判失败后错误页不
 * 再是终态——继续以诊断区 500ms 节奏读 video.currentTime，确认
 * 持续前进即自动清除错误页回播放态。只在原生路径接线：软解判
 * 失败后实例即销毁，没有可观察的、会前进的时钟。 */
const lateRecovery = new LateRecoveryWatcher()
/** 最近一次原生暂停开始的时刻（毫秒）：喂给观察器的 pausedAt；正在播为 null */
let nativePausedAt: number | null = null

/** 当前播放管线（写到 .wp-root 的 data-pipeline）：软解 soft / L1 remux mse / 原生 native */
const pipelineKind = computed(() =>
  softActive.value ? 'soft' : remuxActive.value ? 'mse' : 'native',
)
const softFailedFor = ref('')
/** 当前软解管线（诊断区用）：'mse' | 'wasm'，无软解实例时 '' */
const softPipeline = ref<'mse' | 'wasm' | ''>('')
/** 最近一次实际管线标签（诊断区用）：实例销毁后 softHandle 为空，
 * 旧口径把软解判死误标「原生」（2026-12-12 真机诊断行误导） */
const lastPipelineLabel = ref('原生')
/** seek 判死保底链阶段（utils/seekRecovery）：用户新起播时重置 */
const seekRecoveryStage = ref<SeekRecoveryStage>('none')
const noticeTitle = computed(() => {
  if (phase.value === 'unsupported') {
    return decodeVerdict.value ? '这个版本浏览器解不了' : '这个格式网页里播不了'
  }
  return '播放没能开始'
})

const isPaused = ref(true)
const currentTime = ref(0)
const duration = ref(0)
// 播放器设置（⚠️11 同步）：先用本地值起播（不阻塞），挂载后异步拉
// 服务端合并补缺（见 applyRemotePlayerPrefs）；本地存取/合并/回推的
// 唯一实现在 @/api/playerPrefs。
const bootPrefs = loadLocalPlayerPrefs()
const rate = ref(
  typeof bootPrefs.rate === 'number' && bootPrefs.rate > 0 ? bootPrefs.rate : 1,
)
/** 自动连播（差距 #20）：缺省开（保持旧行为），关后播完停在本集；
    随播放器偏好一同持久化（见 currentPlayerPrefs） */
const autoPlayNext = ref(bootPrefs.autoPlayNext !== false)
/** 帧率微调匹配（同步自适应刷新率 P1）：默认关；开时内容帧率接近
    整除刷新率才微调速率对齐（见 applyEffectiveRate），随偏好持久化 */
const microRateMatch = ref(bootPrefs.microRateMatch === true)
/** 显示刷新率实测（挂载时 rAF 采样一次，非常驻）；iOS Safari rAF
    钳 60，测值是下限不是面板真值，诊断层标注 */
const displayHz = ref<number | null>(null)
const displayHzLowerBound = ref(false)
/** rVFC 实测内容帧率（流信息无 FrameRate 时兜底） */
const measuredFps = ref<number | null>(null)
const frameTracker = new FrameSyncTracker()
let rvfcHandle: number | null = null
let rvfcFrameCount = 0
let lastRvfcUiAt = 0
/** 当前生效的微调因子（1＝未微调），诊断层可见 */
const appliedMicroFactor = ref(1)
/** 播放信息叠显（差距 #17）：设置里的开/关，开时键值信息叠在画面一角 */
const infoVisible = ref(false)
const controlsVisible = ref(true)
const locked = ref(false)
const seeking = ref(false)
const seekPreview = ref(0)

const danmakuOpen = ref(false)
const subtitleOpen = ref(false)
const settingsOpen = ref(false)
/** 设置面板当前子页（控制栏「选集」钮直接开 episodes 子页，激活态跟它走） */
const settingsView = ref<'main' | 'versions' | 'episodes' | 'speed'>('main')
const togetherOpen = ref(false)
/** 四个播放器弹层是否有任一个开着（窄高横屏下据此收起控制条，
 * 给弹层腾满高度，见样式里的 @media (max-height:500px)） */
const anySheetOpen = computed(
  () => danmakuOpen.value || subtitleOpen.value || settingsOpen.value || togetherOpen.value,
)
// primarySub / secondarySub / subtitleDelayMs / subtitleFontSize 由
// usePlayerSubtitles（见下方「字幕」段）持有并返回，这里不再重复声明。
const danmaku = ref<DanmakuSettings>(loadDanmaku())

// ---------- 站内弹幕（数据面） ----------
// 站点开关（后端 danmaku_enabled）关时拉取口 404 → danmakuSiteOn=false，
// 弹幕按钮/发送行/弹幕层整组不渲染。数据按 180 秒时间窗分片拉取、
// 合并进 danmakuPool（按 id 去重、按时间轴排序），播放头走到点上冒出。
// external_pending 的窗（外部源后台填充中）短间隔重试同一窗，
// 窗口径见 utils/danmakuWindow（2026-12-30 首窗回空不重试事故）。
const danmakuSiteOn = ref(false)
const danmakuPool = ref<DanmakuItem[]>([])
interface FlyingDanmaku {
  key: number
  text: string
  /** 轨道序号（调试/去重用） */
  lane: number
  /** 距弹幕层顶部的像素位置（按当前区域/字号算好，翻屏不改） */
  topPx: number
  duration: number
  sizePx: number
}
const flying = ref<FlyingDanmaku[]>([])
/** 已拉完的窗起始秒集合（pending 窗不入集，重试到最终结果才入） */
let danmakuWindowsDone = new Set<number>()
/** 正在拉的窗起始秒集合（防同窗并发重复拉） */
let danmakuWindowsFetching = new Set<number>()
/** pending 窗已重试次数（窗起始秒 → 次数） */
let danmakuPendingAttempts = new Map<number, number>()
/** 当前弹幕条目 guid + 代际：换集/卸载后旧重试与旧响应作废 */
let danmakuGuid = ''
let danmakuGeneration = 0
let danmakuSpawnIdx = 0
let danmakuLastTick = 0
let danmakuKeySeq = 1
const danmakuTimers = new Set<number>()

let controlsTimer: number | undefined
let toastTimer: number | undefined
let probeTimer: number | undefined
let probeTimer2: number | undefined
/** 原生路径已接收字节轮询（Chromium webkit 解码字节计数） */
let prepByteTimer: number | undefined
let lastOpenAt = 0
let startedFromResume = false
/** 换源时挂的「元数据到了再定位」监听：只允许存在一份，换源/卸载
 * 时必须拆掉（否则旧闭包会拿旧进度拖新源） */
let pendingMetaSeek: { el: HTMLVideoElement; fn: () => void } | null = null
function clearPendingMetaSeek(): void {
  if (!pendingMetaSeek) return
  try {
    pendingMetaSeek.el.removeEventListener('loadedmetadata', pendingMetaSeek.fn)
  } catch {
    /* 节点已销毁 */
  }
  pendingMetaSeek = null
}
let lastVideoErrorAt = 0

// ---------- 一起看 ----------
// 通道只传控制事件与进度，取流仍走本页自己的 PlaybackInfo（各自
// 账号的签名链路），见 composables/useWatchTogether.ts 的红线说明。
const userStore = useUserStore()
const selfUserId = computed(() => userStore.user?.id ?? 0)
const wtJoinCode = computed(() =>
  String(route.query.wt || '').trim().toUpperCase(),
)
let wtSuppressUntil = 0
let wtPendingAlign: { position: number; playing: boolean; at: number } | null =
  null
let wtStateTimer: number | undefined
// 同步参数（G-192~G-199）：本机播放行为，本地持久化、不广播
const wtSyncParams = ref<WtSyncParams>(loadWtSyncParams())
let wtLastAnchor: WtState | null = null
let wtCorrecting = false
let wtRateHeld = false
let wtAlignTimer: number | undefined

const wt = useWatchTogether({
  onCreated: () => {
    showToast('一起看已创建，把链接发给朋友')
  },
  onJoined: (snap: WtSnapshot) => {
    wtLastAnchor = snap.state
    wtPendingAlign = {
      position: snap.state.position,
      playing: snap.state.playing,
      at: Date.now(),
    }
    togetherOpen.value = false
    showToast('已加入一起看，正在对齐进度')
    if (phase.value === 'idle') void start(false)
    else if (phase.value === 'playing') wtConsumeAlign()
  },
  onEvent: (e) => {
    if (phase.value !== 'playing' && phase.value !== 'preparing') return
    const v = videoEl.value
    if (!v) return
    wtSuppressUntil = Date.now() + 900
    const who = e.from_username || '同伴'
    if (e.event === 'seek') {
      wtSafeSeek(e.position)
      showToast(`${who} 跳到了 ${formatClock(e.position)}`)
    } else if (e.event === 'play') {
      // 硬对齐阈值走同步参数「直接对齐」（G-196，取代旧写死 2.5 秒）
      if (
        Math.abs((v.currentTime || 0) - e.position) >
        wtSyncParams.value.directMs / 1000
      ) {
        wtSafeSeek(e.position)
      }
      void v.play().catch(() => {})
      showToast(`${who} 继续播放`)
    } else if (e.event === 'pause') {
      v.pause()
      showToast(`${who} 暂停了`)
    }
  },
  onSync: (s) => {
    if (phase.value !== 'playing') return
    const v = videoEl.value
    if (!v) return
    // 锚点只存最新一份：纠偏判定在 wtEvaluateDrift 里按同步参数
    // 分段处理（G-194~G-197），自查定时器（G-198）共用同一判定
    wtLastAnchor = s
    if (s.playing && v.paused) {
      wtSuppressUntil = Date.now() + 900
      void v.play().catch(() => {})
    } else if (!s.playing && !v.paused) {
      wtSuppressUntil = Date.now() + 900
      v.pause()
    }
    wtEvaluateDrift()
  },
  onMemberJoined: (m) => {
    showToast(`${m.username || '朋友'} 加入了一起看`)
  },
  onMemberLeft: () => {
    showToast('有成员退出了一起看')
  },
  onHostChanged: (hostId) => {
    if (hostId === selfUserId.value) showToast('房主转给了你')
  },
  onEnded: (reason) => {
    wtPendingAlign = null
    wtResetSyncEngine()
    showToast(reason === 'disconnected' ? '一起看连接断了' : '一起看已结束')
  },
  onError: (message) => {
    showToast(message)
  },
})
const {
  inRoom: wtInRoom,
  isHost: wtIsHost,
  code: wtCode,
  members: wtMembers,
  busy: wtBusy,
  lastError: wtError,
} = wt

const wtInviteLink = computed(() =>
  wtCode.value
    ? `${window.location.origin}/play/${itemId.value}?wt=${wtCode.value}`
    : '',
)

/** 房主独控（G-189）：在房且非房主时，播放/暂停/拖动不可操作，
 *  本地播放由同步引擎跟随房主；音量/退出等个人操作不受影响 */
const wtGuestLocked = computed(() => wtInRoom.value && !wtIsHost.value)

function wtSafeSeek(pos: number): void {
  const v = videoEl.value
  if (!v || !Number.isFinite(pos)) return
  try {
    v.currentTime = Math.max(0, pos)
  } catch {
    /* 不支持定位的流忽略 */
  }
}

/** 同步引擎代管倍速：与用户手动倍速（onRate）分开记账，离房时归还 */
function wtSetRate(r: number): void {
  const v = videoEl.value
  if (!v || !Number.isFinite(r) || r <= 0) return
  wtRateHeld = true
  if (Math.abs((v.playbackRate || 1) - r) > 0.001) {
    try {
      v.playbackRate = r
    } catch {
      /* 个别流不支持调速，忽略 */
    }
  }
}

/**
 * 成员侧一次纠偏判定（G-194~G-198）：锚点到达与周期自查共用。
 * 差 ≤开始纠偏不动；开始纠偏~直接对齐走倍速微调，收敛到结束纠偏
 * 以内恢复锚点倍速（迟滞对）；超直接对齐直接 seek 硬对齐。
 */
function wtEvaluateDrift(): void {
  const anchor = wtLastAnchor
  const v = videoEl.value
  if (!anchor || !v || phase.value !== 'playing') return
  if (wtIsHost.value) return
  if (!anchor.playing) {
    // 房主暂停：本地跟停由 onSync 处理，这里只收掉纠偏倍速
    if (wtCorrecting) {
      wtCorrecting = false
      wtSetRate(anchor.rate || 1)
    }
    return
  }
  if (v.paused) return
  const target = wtTargetPosition(anchor, Date.now())
  const diffMs = (target - (v.currentTime || 0)) * 1000
  const d = decideWtDrift({
    diffMs,
    correcting: wtCorrecting,
    params: wtSyncParams.value,
    baseRate: anchor.rate || 1,
  })
  wtCorrecting = d.correcting
  if (d.action === 'seek') {
    wtSuppressUntil = Date.now() + 900
    wtSetRate(d.rate)
    wtSafeSeek(target)
  } else if (d.action === 'rate' || d.action === 'restore') {
    wtSetRate(d.rate)
  }
}

/** 离房/结束：停纠偏，倍速还给用户自己的播放偏好 */
function wtResetSyncEngine(): void {
  if (wtRateHeld) wtSetRate(rate.value)
  wtRateHeld = false
  wtCorrecting = false
  wtLastAnchor = null
}

/** 成员周期自查定时器（G-198）：间隔随同步参数，应用设置后即时重建 */
function wtRestartAlignTimer(): void {
  window.clearInterval(wtAlignTimer)
  wtAlignTimer = window.setInterval(() => {
    if (wtInRoom.value && !wtIsHost.value) wtEvaluateDrift()
  }, wtSyncParams.value.intervalMs)
}

/** 「应用设置」（G-199）：保存本地持久化并即时生效 */
function onApplyWtSyncParams(p: WtSyncParams): void {
  wtSyncParams.value = saveWtSyncParams(p)
  wtRestartAlignTimer()
  wtEvaluateDrift()
}

function wtConsumeAlign(): void {
  const pending = wtPendingAlign
  if (!pending) return
  wtPendingAlign = null
  const v = videoEl.value
  if (!v) return
  const elapsed = pending.playing ? (Date.now() - pending.at) / 1000 : 0
  wtSuppressUntil = Date.now() + 900
  wtSafeSeek(pending.position + elapsed)
  if (!pending.playing) v.pause()
}

/** 本地控制动作往房间广播；刚应用完远端事件的抑制窗内不回声 */
function wtBroadcast(kind: 'play' | 'pause' | 'seek'): void {
  if (!wtInRoom.value) return
  if (Date.now() < wtSuppressUntil) return
  const v = videoEl.value
  wt.sendEvent(
    kind,
    v?.currentTime || currentTime.value,
    kind === 'seek' ? !isPaused.value : undefined,
  )
}

function onWtLeave(): void {
  wt.leave()
  wtResetSyncEngine()
  togetherOpen.value = false
}

function onWtDissolve(): void {
  wt.dissolve()
  wtResetSyncEngine()
  togetherOpen.value = false
  showToast('一起看已结束')
}

// ---------- 基础派生 ----------

const itemId = computed(() => String(route.params.id || ''))
const backdropSrc = computed(() => (item.value ? backdropUrl(item.value, 1280) : ''))
const isEpisode = computed(() => item.value?.Type === 'Episode')

const displayTitle = computed(() => {
  const it = item.value
  if (!it) return ''
  if (it.Type === 'Episode' && it.SeriesName) {
    const s = it.ParentIndexNumber
    const e = it.IndexNumber
    const se = s != null && e != null ? ` S${s}E${e}` : ''
    return `${it.SeriesName}${se} · ${it.Name}`
  }
  return it.Name
})

/** 顶栏标题是否在位（2026-12-11 友站录屏 f_10s/f_20s：一律学友站——
    标题只在播放中出现（圆钮 Ø43＋14px 标题并列）；未开始/准备态
    （idle/preparing）顶栏只有「← 返回」文字胶囊＋一起看，无标题。
    displayTitle 为空（元数据未载入）时同样退回文字胶囊。 */
const hasTopTitle = computed(() => phase.value === 'playing' && displayTitle.value !== '')

const episodeLine = computed(() => {
  const it = item.value
  if (!it) return ''
  /* 友站 f_10s 左下小行（2026-12-11）：「剧集 · 45 分钟 · 从 0:35 继续」——
     类型 · 片长 · 续播点，不重复集名（集名由下方大标题承担）。
     无续播点时只剩「类型 · 片长」；电影同式（「电影 · 片长」）。 */
  const durSec = ticksToSeconds(it.RunTimeTicks)
  const dur = durSec > 0 ? ` · ${Math.round(durSec / 60)} 分钟` : ''
  const kind = it.Type === 'Episode' ? '剧集' : '电影'
  if (resumeSeconds.value > 5) {
    return `${kind}${dur} · 从 ${formatClock(resumeSeconds.value)} 继续`
  }
  return `${kind}${dur}`
})

// 断点续播点与本地记录：上报 + 续播已拆到 composables/player/usePlaybackReport.ts（F2）。
// 续播点口径不变：query.at 优先 → 服务端进度与本地记录（同条目同版本 24h 内）取更新者。
const {
  resumeSeconds,
  localResumeSeconds,
  applyLocalResume,
  saveResumeProgress,
  reportStartIfNeeded,
  sendProgress,
  sendStopped,
  clearReportedPlaying,
  stopProgressTimer,
} = usePlaybackReport({
  item,
  itemId,
  phase,
  currentTime,
  videoEl,
  currentSource,
  playbackInfo,
  getLineBase: () => lineBase.value,
  getQuery: () => route.query,
  // 软解路（画布）下 videoEl 的 currentTime 会残留旧值：上报/断点切到 currentTime，
  // 原生与 L1 remux 都走 videoEl（当前画面确实是它）。
  videoActive: () => !softActive.value,
})

/**
 * 右下规格标签的源：跟随当前所选/在播版本，解析口径见
 * utils/playerSpec.ts（正在播 → PlaybackInfo 选定 → query.ms 命中
 * 的条目源 → query.ms 命中的版本行 → 命中不了不显示 → 没选版本才
 * 回落条目首源）。第一轮只修到条目源一档：Versions 形态下 query.ms
 * 是版本条目 id，条目 MediaSources 里只有主源，准备阶段（标签唯一
 * 显示的阶段）current 为空、PlaybackInfo 还没到，标签照样显示主源
 * 2160p REMUX 的「4K SDR HEVC / 92.6 Mbps」（2026-11-25 复测）。
 * 所以这里必须把 item.Versions 也传进去，让解析走版本行一档。
 */
const specSource = computed(() =>
  resolveSpecSource({
    current: currentSource.value,
    playbackPicked: playbackInfo.value
      ? pickSource(playbackInfo.value, String(route.query.ms || '') || undefined)
      : null,
    wantedId: String(route.query.ms || ''),
    itemSources: item.value?.MediaSources,
    versionRows: item.value?.Versions,
  }),
)

const specChips = computed(() => specChipsOf(specSource.value))

/** 右下规格主行：如「1080p SDR HEVC」，照录屏右下角的粗体规格行；口径见 utils/playerSpec.specHeadlineOf（与 chips 同一套回落） */
const specHeadline = computed(() => specHeadlineOf(specSource.value))

/** 右下码率行：视频+音频码率合计，没有数据就不显示，不编数 */
const bitrateText = computed(() => {
  const src = specSource.value
  if (!src) return ''
  const total = streamsOf(src)
    .filter((s) => s.Type === 'Video' || s.Type === 'Audio')
    .reduce((sum, s) => sum + (s.BitRate || 0), 0)
  if (!total) return ''
  return `${(total / 1_000_000).toFixed(1)} Mbps`
})

/** 准备卡状态行（照友站序列，决策逻辑在 utils/prepStatus.ts）：
 * 空行→正在打开源→慢态（带真实已接收字节）→正在分析容器（容器小写） */
const prepStatusText = computed(() => {
  // 等转存子态：准备卡复用同一形态，step 0 位置写等转存文案
  // （预计约 X 秒 / 比平时慢），不加进度条（G-172）。
  if (waitActive.value) return waitEtaText.value
  return prepStatusTextFor({
    step: prepStepIndex.value,
    slow: prepSlow.value,
    receivedBytes: prepReceivedBytes.value,
    container: currentSource.value?.Container,
    softActive: softActive.value,
    softLoadDone: softLoadDone.value,
  })
})

const chromeVisible = computed(
  () => phase.value !== 'playing' || (controlsVisible.value && !locked.value),
)

const progressPermille = computed(() => {
  const t = seeking.value ? seekPreview.value : currentTime.value
  if (!duration.value) return 0
  return Math.min(1000, Math.round((t / duration.value) * 1000))
})
/* 进度条自绘层（线 C）：fill 用 scaleX(0–1) 走合成层，圆点定位用百分比。
   旧版由 JS 拼 background 渐变画轨（progressBackground），悬停/拖动无法
   平滑加粗；现改成 .wp-track / .wp-thumb 两个独立层，原生 range 只留命中。 */
const progressRatio = computed(() => progressPermille.value / 1000)
const progressPct = computed(() => progressPermille.value / 10)

/* ---------- 章节分段（四项细节 #2） ---------- */

/** 章节数据源：正在播的版本 → PlaybackInfo 选定源 → 条目首源。
 * 章节是 MediaSource 级字段（后端 readapi.chaptersForItem 下发，
 * 还包含片头/片尾标记），未起播时也能从条目详情拿到分段。 */
const chaptersSource = computed<EmbyMediaSource | null>(() => {
  if (currentSource.value) return currentSource.value
  const info = playbackInfo.value
  const picked = info
    ? pickSource(info, String(route.query.ms || '') || undefined)
    : null
  return picked ?? item.value?.MediaSources?.[0] ?? null
})
/** 章节分段（只含 MarkerType=Chapter；无章节数据时为空数组） */
const chapters = computed(() =>
  chapterSegments(
    chaptersSource.value?.Chapters,
    duration.value || ticksToSeconds(item.value?.RunTimeTicks),
  ),
)
const chapterTicks = computed(() =>
  chapterTickOffsets(chapters.value, duration.value),
)
/** 进度条悬停位置（百分比 0–100 与对应时刻）：章节气泡与时刻气泡共用；
 * 无章节时 hoverPct 也照样更新（时刻码气泡要跟随） */
const hoverPct = ref<number | null>(null)
const hoverChapter = ref<{ pct: number; time: number } | null>(null)
/** 按下进度条（尚未产生 input 的瞬间也算拖动）：用于加厚轨道/放大圆点 */
const seekDragging = ref(false)
function onSeekGrab(): void {
  if (wtGuestLocked.value) return
  seekDragging.value = true
  resetRemuxStallWatch()
  pokeControls()
}
function onSeekRelease(): void {
  seekDragging.value = false
}
const chapterTip = computed<{ left: string; title: string; at: string } | null>(() => {
  if (!chapters.value.length || !duration.value) return null
  // 拖动中优先显示拖动点所在章节（手机没有鼠标悬停）
  const base = seeking.value
    ? { pct: (seekPreview.value / duration.value) * 100, time: seekPreview.value }
    : hoverChapter.value
  if (!base) return null
  const seg = chapterAt(chapters.value, base.time)
  if (!seg) return null
  return {
    left: `${Math.min(94, Math.max(6, base.pct)).toFixed(3)}%`,
    title: `第 ${seg.index} 章 · ${seg.title}`,
    at: formatClock(base.time),
  }
})
/* 无章节时的时刻码气泡（线 C）：悬停看预览时刻、按住/拖动看 seek 目标时刻。
 * 有章节时气泡由 chapterTip 承担（已含章节名＋时刻），不叠两枚。*/
const timeTip = computed<{ left: string; at: string } | null>(() => {
  if (!duration.value || chapters.value.length) return null
  const dragging = seeking.value || seekDragging.value
  if (dragging) {
    const t = seeking.value ? seekPreview.value : currentTime.value
    const pct = Math.min(100, Math.max(0, (t / duration.value) * 100))
    return { left: `${Math.min(97, Math.max(3, pct)).toFixed(2)}%`, at: formatClock(t) }
  }
  if (hoverPct.value !== null) {
    return {
      left: `${Math.min(97, Math.max(3, hoverPct.value)).toFixed(2)}%`,
      at: formatClock((hoverPct.value / 100) * duration.value),
    }
  }
  return null
})
/** 进度条的读屏值：带当前章节名（无章节时退回普通时刻） */
const chapterAriaText = computed(() => {
  const now = formatClock(currentTime.value)
  const seg = chapterAt(chapters.value, currentTime.value)
  return seg ? `${now}，${seg.title}` : now
})
function onProgressHover(e: MouseEvent): void {
  const rect = (e.currentTarget as HTMLElement).getBoundingClientRect()
  if (!rect.width) return
  const pct = ((e.clientX - rect.left) / rect.width) * 100
  const clamped = Math.min(100, Math.max(0, pct))
  hoverPct.value = clamped
  if (!chapters.value.length || !duration.value) return
  hoverChapter.value = { pct: clamped, time: (clamped / 100) * duration.value }
}
function onProgressLeave(): void {
  hoverChapter.value = null
  hoverPct.value = null
}

const subtitleTracks = computed<SubtitleTrackOption[]>(() => {
  return streamsOf(currentSource.value)
    .filter((s) => s.Type === 'Subtitle' && s.IsTextSubtitleStream && s.DeliveryUrl)
    .map((s) => ({
      index: s.Index,
      label: s.DisplayTitle || s.Language || `字幕 ${s.Index}`,
      language: s.Language,
    }))
})

/** 图形字幕（PGS 等）：原生路不列（<track> 只吃文本字幕）；软解
    模式下列出来，选中时给明确提示而不是静默无字幕（AVPlayer 的
    字幕渲染同样只吃文本字幕）。只在 softActive 时非空。 */
const graphicSubtitleTracks = computed<SubtitleTrackOption[]>(() => {
  if (!softActive.value) return []
  return streamsOf(currentSource.value)
    .filter((s) => s.Type === 'Subtitle' && !s.IsTextSubtitleStream)
    .map((s) => ({
      index: s.Index,
      label: `${s.DisplayTitle || s.Language || `字幕 ${s.Index}`}（图形字幕）`,
      language: s.Language,
    }))
})
const sheetSubtitleTracks = computed<SubtitleTrackOption[]>(() => [
  ...subtitleTracks.value,
  ...graphicSubtitleTracks.value,
])
function isGraphicSubtitleIndex(index: number | null): boolean {
  return index != null && graphicSubtitleTracks.value.some((t) => t.index === index)
}

const sourceOptions = computed<SourceOption[]>(() => {
  return (playbackInfo.value?.MediaSources || []).map((s) => {
    const vs = videoStreamOf(s)
    const parts = [resolutionLabel(vs), vs?.Codec?.toUpperCase()].filter(Boolean)
    const verdict = verdictCache.value.get(s.Id)
    const metaParts = [
      s.Size ? formatSize(s.Size) : '',
      verdict && (verdict.badVideo || verdict.badAudio) ? '浏览器解不了' : '',
    ].filter(Boolean)
    return {
      id: s.Id,
      label: s.Name || parts.join(' ') || '默认版本',
      meta: metaParts.length ? metaParts.join(' · ') : undefined,
    }
  })
})
const currentSourceLabel = computed(() => {
  const hit = sourceOptions.value.find((o) => o.id === currentSource.value?.Id)
  return hit?.label || currentSource.value?.Name || ''
})

const episodeOptions = computed<EpisodeOption[]>(() =>
  episodes.value.map((ep) => ({
    id: ep.Id,
    label:
      ep.IndexNumber != null ? `第${ep.IndexNumber}集 · ${ep.Name}` : ep.Name,
  })),
)
const currentEpisodePos = computed(() =>
  episodes.value.findIndex((ep) => ep.Id === item.value?.Id),
)
const prevEpisode = computed(() =>
  currentEpisodePos.value > 0 ? episodes.value[currentEpisodePos.value - 1] : undefined,
)
const nextEpisode = computed(() =>
  currentEpisodePos.value >= 0 && currentEpisodePos.value < episodes.value.length - 1
    ? episodes.value[currentEpisodePos.value + 1]
    : undefined,
)

const infoLines = computed<InfoLine[]>(() => {
  const src = currentSource.value
  const vs = videoStreamOf(src)
  const audio = streamsOf(src).find((s) => s.Type === 'Audio')
  const lines: InfoLine[] = [
    { label: '条目', value: displayTitle.value || '—' },
    { label: '版本', value: currentSourceLabel.value || '—' },
    { label: '容器', value: (src?.Container || '—').toUpperCase() },
    {
      label: '分辨率',
      value: vs?.Width && vs?.Height ? `${vs.Width}×${vs.Height}` : '—',
    },
    { label: '视频编码', value: (vs?.Codec || '—').toUpperCase() },
    { label: '音频编码', value: (audio?.Codec || '—').toUpperCase() },
    { label: '大小', value: src?.Size ? formatSize(src.Size) : '—' },
    {
      label: '进度',
      value: `${formatClock(currentTime.value)} / ${formatClock(duration.value)}`,
    },
    { label: '倍速', value: `${rate.value}x` },
    {
      label: '帧同步',
      value: frameSyncDiagLine().replace(/^帧同步：/, ''),
    },
  ]
  return lines
})

// ---------- 工具 ----------

function formatClock(sec: number): string {
  if (!Number.isFinite(sec) || sec < 0) sec = 0
  const s = Math.floor(sec % 60)
  const m = Math.floor((sec / 60) % 60)
  const h = Math.floor(sec / 3600)
  const mm = h > 0 ? String(m).padStart(2, '0') : String(m)
  const ss = String(s).padStart(2, '0')
  return h > 0 ? `${h}:${mm}:${ss}` : `${mm}:${ss}`
}
function formatSize(bytes: number): string {
  if (bytes >= 1e9) return `${(bytes / 1e9).toFixed(1)} GB`
  if (bytes >= 1e6) return `${(bytes / 1e6).toFixed(0)} MB`
  return `${bytes} B`
}
function showToast(text: string): void {
  toast.value = text
  window.clearTimeout(toastTimer)
  toastTimer = window.setTimeout(() => (toast.value = ''), 2600)
}
function loadDanmaku(): DanmakuSettings {
  // 本地存取收敛在 @/api/playerPrefs（新键整对象 + 旧键 danmaku 补入）
  return withDanmakuDefaults(loadLocalPlayerPrefs().danmaku)
}
function errorText(e: unknown, fallback: string): string {
  return playerErrorText(e, fallback)
}

// ---------- 数据加载 ----------

async function loadItem(id: string): Promise<void> {
  phase.value = 'loading'
  playbackInfo.value = null
  currentSource.value = null
  episodes.value = []
  try {
    const it = await embyApi.getItem(id)
    item.value = it
    document.title = `${it.Name} · 播放`
    // 剧集/季容器不能直接取流（2026-12-14 「服务器没有下发可播放的
    // 地址」事故的根因）：Series/Season 本身没有文件，PlaybackInfo
    // 只回 `{"MediaSources":[]}`。这里先自动解出续看集/首集，再把
    // 地址换成该集的 ID——路由 watcher 会按新 ID 重新走一遍加载，
    // 选集列表也顺手拿到了。
    if ((it.Type === 'Series' || it.Type === 'Season') && !(it.MediaSources || []).length) {
      const ep = await resolveContainerToEpisode(it)
      if (ep) {
        showToast(`已为你定位到 ${episodeCodeOf(ep)}`)
        void router.replace({
          name: 'web-player',
          params: { id: ep.Id },
          query: route.query,
        })
        return
      }
      noticeText.value = '这部剧还没有可播放的集，稍后再试。'
      phase.value = 'error'
      return
    }
    // 站内弹幕：条目定了就探一次站点开关并预拉首窗（关时 404 静默隐藏）
    void initDanmaku(id)
    if (it.Type === 'Episode' && it.SeriesId) {
      embyApi
        .getEpisodes(it.SeriesId, it.SeasonId || undefined)
        .then((eps) => (episodes.value = sortEpisodes(eps)))
        .catch(() => {})
    }
    phase.value = 'idle'
  } catch (e) {
    noticeText.value = errorText(e, '条目加载失败，可能不存在或不在你的可见范围内。')
    phase.value = 'error'
  }
}

/** 剧集/季容器 → 待播的那一集（续看集 / 首个未看集 / 第一集）；
 * 拉不到集列表返回 null，由调用方给人话。 */
async function resolveContainerToEpisode(it: EmbyItem): Promise<EmbyItem | null> {
  const seriesId = it.Type === 'Season' ? it.SeriesId || '' : it.Id
  const seasonId = it.Type === 'Season' ? it.Id : undefined
  if (!seriesId) return null
  try {
    const eps = await embyApi.getEpisodes(seriesId, seasonId)
    const pick = pickEpisodeForPlayback(eps)
    if (eps.length) episodes.value = sortEpisodes(eps)
    if (!pick) return null
    return eps.find((ep) => ep.Id === pick.Id) || null
  } catch {
    return null
  }
}

/** 集号文案（S1E3）：「已为你定位到…」的轻提示与标题行同口径 */
function episodeCodeOf(ep: EmbyItem): string {
  const s = ep.ParentIndexNumber
  const e = ep.IndexNumber
  if (s == null && e == null) return ep.Name || '这一集'
  return `S${s ?? 1}E${e ?? 1}`
}

function pickSource(info: PlaybackInfoResult, wantedId?: string): EmbyMediaSource | null {
  const list = info.MediaSources || []
  if (wantedId) {
    const hit = list.find((s) => s.Id === wantedId)
    if (hit) return hit
  }
  return list.find((s) => s.DirectStreamUrl) || list[0] || null
}

// ---------- 弹层选线 / 选字幕（路由 query 契约，见 PlayerSchemeSheet） ----------

/** 已校验的选定线路入口（空串 = 账号默认入口）。本次播放的 EA 请求
    （PlaybackInfo + 会话上报）都走它；流地址仍由服务端下发不改。 */
const lineBase = ref('')
let lineResolvedFor: string | null = null

/** 认弹层带来的 line 参数：必须命中账号下发清单才生效，手改不认 */
async function ensureLineBase(): Promise<void> {
  const raw = String(route.query.line || '')
  if (lineResolvedFor === raw) return
  lineResolvedFor = raw
  lineBase.value = raw ? await validatePlayLine(raw) : ''
}

/** 认弹层带来的 sub 参数：off = 本次不挂字幕；数字 = 字幕流 Index
    （须是本条目某源的文本字幕轨才认，最终挂哪条由 rebuild 时按源过滤）。
    没带 sub 时保持服务端默认轨口径。 */
function applyRouteSub(): void {
  const raw = String(route.query.sub || '')
  if (raw === 'off') {
    primarySub.value = null
    return
  }
  const idx = raw ? Number(raw) : NaN
  if (Number.isFinite(idx)) {
    const ok = (item.value?.MediaSources || []).some((ms) =>
      streamsOf(ms).some(
        (s) => s.Type === 'Subtitle' && s.IsTextSubtitleStream && s.DeliveryUrl && s.Index === idx,
      ),
    )
    if (ok) {
      primarySub.value = idx
      return
    }
  }
  const dft = item.value?.MediaSources?.[0]?.DefaultSubtitleStreamIndex
  if (dft != null && primarySub.value === null) primarySub.value = dft
  // loadItem 异步回来时可能已在播（remux/原生都已起播）：预选轨刚定下来，
  // 必须补装 cue，否则「已选字幕却不显示」（2026-12-30 真机：sub=2 预选、
  // remux 起播后全程无字幕请求，手动换轨才触发装载）。
  if (primarySub.value !== null && !softActive.value) void loadSubtitleCues()
}

// ---------- 起播 ----------

/** 等转存子态（等待优化第三层）：PI 409 或无 DirectStreamUrl 且
 *  play-status 判定 preparing 时，不直接报错，留在准备卡里等转存
 *  （每 3 秒轮询 play-status，上限 180 秒；ready 后重取 PI 自动续
 *  播，failed 显示人话，超时留手动重试）。预算以首次进入等待态的
 *  wall-clock 起算，跨 start() 重试不重置；超时/手动重试/备好后是
 *  新一轮等待，预算才重置。切后台停轮询但预算照走；卸载/重试时
 *  token+1 使旧循环静默退出。不与现有 12 秒慢提示/30 秒判失败
 *  计时器混用（等转存期间 openSource 没跑，那两个计时器没武装）。 */
const WAIT_POLL_MS = 3000
const WAIT_BUDGET_MS = 180000
const waitActive = ref(false)
const waitEtaText = ref('')
let waitStartedAt = 0
let waitToken = 0

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => window.setTimeout(resolve, ms))
}

function applyWaitStatus(s: PlayStatus) {
  waitEtaText.value = s.slow
    ? '比平时慢，还在备'
    : s.eta_seconds !== null && s.eta_seconds !== undefined
      ? `正在准备片源，预计约 ${s.eta_seconds} 秒`
      : '正在准备片源，请稍等'
}

function stopWait(resetBudget: boolean) {
  waitToken++
  waitActive.value = false
  if (resetBudget) waitStartedAt = 0
}

async function waitForPreparing(first: PlayStatus): Promise<void> {
  // 预算只在新一轮等待开始时起算；同一轮内 start() 重进不重置。
  if (waitStartedAt === 0) waitStartedAt = Date.now()
  waitActive.value = true
  phase.value = 'preparing'
  prepStepIndex.value = 0
  prepSlow.value = false
  prepReceivedBytes.value = null
  applyWaitStatus(first)
  const token = ++waitToken
  while (token === waitToken && waitActive.value) {
    if (Date.now() - waitStartedAt > WAIT_BUDGET_MS) {
      stopWait(true)
      noticeText.value =
        '等了 3 分钟还没备好，可能是池子正忙，点「再试一次」会重新排队'
      phase.value = 'error'
      return
    }
    // 切后台停轮询（预算照走），回来继续等。
    if (!document.hidden) {
      try {
        const s = await fetchPlayStatus(item.value?.Id ?? '')
        if (token !== waitToken || !waitActive.value) return
        if (s.state === 'ready') {
          stopWait(true)
          // 先清 playbackInfo 缓存再重取 PI，免得用旧的无地址结果
          playbackInfo.value = null
          await start(false)
          return
        }
        if (s.state === 'failed') {
          stopWait(true)
          const copy = failCopyFor(s.reason, s.route)
          noticeText.value = `${copy.title}。${copy.sub}`
          phase.value = 'error'
          return
        }
        if (s.state === 'preparing') applyWaitStatus(s)
        // idle：转存单还没建，继续等（不判死）。
      } catch {
        // 轮询失败不中断等待（网络抖动不该直接判死），下次继续。
      }
    }
    await sleep(WAIT_POLL_MS)
  }
}

/** PI 没给可播地址时：以 play-status 为准——preparing 就进等转存
 *  子态，failed 就显示人话，都处理了返回 true；否则回 false，
 *  调用方走原有报错路径。不解析 PI 错误文案。 */
async function maybeWaitForPreparing(): Promise<boolean> {
  let s: PlayStatus
  try {
    s = await fetchPlayStatus(item.value?.Id ?? '')
  } catch {
    return false
  }
  if (s.state === 'preparing') {
    await waitForPreparing(s)
    return true
  }
  if (s.state === 'failed') {
    const copy = failCopyFor(s.reason, s.route)
    noticeText.value = `${copy.title}。${copy.sub}`
    phase.value = 'error'
    return true
  }
  return false
}

async function start(restart: boolean): Promise<void> {
  // iOS 静音开关层（2026-12-11 真机复现）：Web Audio 默认走环境
  // 声道，手机侧边静音开关开着时即使 AudioContext running 也没声；
  // 必须在建上下文之前、同一手势内同步把 audioSession 置为
  // playback 路由到媒体声道（iOS 17+；不支持的浏览器是空操作）。
  // 放 prewarm 之前：prewarm 建的上下文要吃到这个会话类型。
  ensurePlaybackAudioSession()
  seekRecoveryStage.value = 'none'
  // “重启”是从头看：断点记录作废（否则下次挂载又续回旧点）。
  if (restart) {
    clearPlayResume()
    localResumeSeconds.value = 0
  }
  // 手势内音频预热（2026-12-11 真机复现）：本函数由“播放”点按
  // 直接触发，同步前缀仍在手势窗口内——先让 libmedia 的
  // AudioContext 在此建好（iOS 上即 running），后续异步 load 里
  // 直接复用，不再走“load 里建 suspended”的老路。类未加载时是无
  // 操作（挂载时已预加载；没赶上靠起播后自动解锁＋常驻提示兜底）。
  void prewarmSoftAudioContext()
  const v = videoEl.value
  if (!v || !item.value) return
  startedFromResume = !restart && resumeSeconds.value > 5
  phase.value = 'preparing'
  prepStepIndex.value = 0
  // 准备态从零开始：初始阶段无状态行，上一轮的慢标记/字节数不许串入
  prepSlow.value = false
  prepReceivedBytes.value = null
  softLoadDone.value = false
  try {
    await ensureLineBase()
    if (!playbackInfo.value) {
      playbackInfo.value = await fetchPlaybackInfoResilient(item.value.Id, lineBase.value || undefined)
    }
    const info = playbackInfo.value
    const wanted = String(route.query.ms || '') || undefined
    const source = pickSource(info, currentSource.value?.Id || wanted)
    if (!source?.DirectStreamUrl) {
      // 没下发可播地址：先问 play-status——正在准备就等转存，
      // 不是准备中才报原有错误。
      if (await maybeWaitForPreparing()) return
      noticeText.value = '服务器没有下发可播放的地址，可能正在准备中，过一会儿再试。'
      phase.value = 'error'
      return
    }
    currentSource.value = source
    prepStepIndex.value = 1
    // 起播前先把所有版本的解码能力探一遍（学友站播放页：先探测、
    // 再决定路径）：选中的版本浏览器明确解不了，就先看能不能走站内
    // 软解兜底，不行再出解码提示卡给出路，不让它白转 30 秒最后误报成
    // 「源暂时不可用」
    decodeVerdict.value = null
    decodeAlt.value = null
    await probeAllSources(info.MediaSources)
    // 一起看晚入者优先对齐房间进度（按快照时间戳外推），盖过本地续播点
    const wtStartAt = wtPendingAlign
      ? wtPendingAlign.position +
        (wtPendingAlign.playing
          ? (Date.now() - wtPendingAlign.at) / 1000
          : 0)
      : null
    await playSource(
      source,
      wtStartAt ?? (startedFromResume ? resumeSeconds.value : 0),
    )
  } catch (e) {
    // PI 409（转存中）：以 play-status 判定 preparing 就等转存，
    // 不是准备中才走原有 409 文案。
    const status = (e as { response?: { status?: number } })?.response?.status
    if (status === 409 && (await maybeWaitForPreparing())) return
    noticeText.value = errorText(e, '取播放地址失败，稍后再试。')
    phase.value = 'error'
  }
}

async function openSource(source: EmbyMediaSource, atSeconds: number): Promise<void> {
  const v = videoEl.value
  if (!v) return
  // 新源加载：上一源若有在飞的原生 seek 看门狗，一并取消
  nativeDriver?.cancel()
  decodeVerdict.value = null
  decodeAlt.value = null
  const url = source.DirectStreamUrl || ''
  const isHls = /\.m3u8($|\?)/i.test(url)
  if (isHls && !v.canPlayType('application/vnd.apple.mpegurl')) {
    noticeText.value =
      '这条线路是 HLS 流，当前浏览器不支持原生 HLS 播放。换 Safari 打开，或用第三方播放器播这一集。'
    phase.value = 'unsupported'
    return
  }
  prepStepIndex.value = 2
  prepSlow.value = false
  lastOpenAt = Date.now()
  // 慢源宽限：网盘/挂载源首开经常十几秒才出元数据。
  // 12 秒没到先提示「有点慢」继续等，30 秒仍没到才判失败，不许慢一点就报错。
  window.clearTimeout(probeTimer)
  window.clearTimeout(probeTimer2)
  probeTimer = window.setTimeout(() => {
    if (phase.value === 'preparing' && v.readyState < 1) prepSlow.value = true
  }, 12000)
  probeTimer2 = window.setTimeout(() => {
    if (phase.value === 'preparing' && v.readyState < 1) {
      failWithDiagnosis(source, '视频数据迟迟没到')
    }
  }, 30000)
  // 已接收字节（原生路径）：Chromium 的 webkit 解码字节计数是真实
  // 计数（已解码≈已接收）；Safari/Firefox 没有这个口径就不轮询、
  // 慢文案不带数值，不编数（G-172）。loadedmetadata/canplay/出错时
  // 随 probeTimer 一起清掉。
  window.clearInterval(prepByteTimer)
  prepByteTimer = window.setInterval(() => {
    const vv = videoEl.value as
      | (HTMLVideoElement & {
          webkitVideoDecodedByteCount?: number
          webkitAudioDecodedByteCount?: number
        })
      | null
    if (!vv) return
    const vb = vv.webkitVideoDecodedByteCount
    const ab = vv.webkitAudioDecodedByteCount
    if (typeof vb === 'number' || typeof ab === 'number') {
      prepReceivedBytes.value = (vb || 0) + (ab || 0)
    }
  }, 500)
  v.src = url
  lastPipelineLabel.value = '原生'
  // 取证轮：记下本次播放签发（sign/exp/版本 guid），诊断区据此
  // 向服务端拉最近 3 笔流请求 Range；换源即清旧记录
  streamSign.value = streamSignFromUrl(url)
  streamRanges.value = []
  applyEffectiveRate()
  if (atSeconds > 0) {
    // 先拆上一份（换源比元数据到得快时，旧监听会在新源的 loadedmetadata
    // 上把播放头拉回旧进度——2026-12-14 切版本/重连路径的实际竞态）
    clearPendingMetaSeek()
    const onMeta = () => {
      try {
        v.currentTime = atSeconds
      } catch {
        /* 个别流不支持定位，忽略 */
      }
      clearPendingMetaSeek()
    }
    v.addEventListener('loadedmetadata', onMeta)
    pendingMetaSeek = { el: v, fn: onMeta }
  }
  void loadSubtitleCues()
  try {
    await v.play()
  } catch {
    /* 自动播放被拦时留在准备态，等用户再点一次开始 */
  }
}

/**
 * 选定版本后的统一入口：路由决策在 utils/playRoute 的纯函数里
 * （风险容器绝不以原生收尾），这里只按路由顺序执行每一步。
 */
let playSourceToken = 0
async function playSource(source: EmbyMediaSource, atSeconds: number): Promise<void> {
  // 每次起播尝试一个代号：异步等待（开关/remux 起播需数秒）期间若用户已切版本/切集，
  // 旧一轮不许再继续执行后续路由步骤去抢新的播放器。
  const runToken = ++playSourceToken
  const staleRun = () => runToken !== playSourceToken || currentSource.value?.Id !== source.Id
  const verdict = verdictCache.value.get(source.Id)
  stopWait(false)
  // 用户/系统主动换源换版本：断流自动重连额度重新开始
  stallAttempts = 0
  resetStallWatch()
  // 每次起播尝试都从干净的准备态开始：慢标记、已接收字节、软解
  // load 完成标记不许串到下一个版本/下一集
  prepSlow.value = false
  prepReceivedBytes.value = null
  softLoadDone.value = false
  firstAudioAt.value = null
  seekGuardState.value = 'idle'
  lateRecovery.reset()
  window.clearInterval(prepByteTimer)
  // 切版本：旧的软解 / L1 remux 实例先停掉，新版本再按决策重建
  if (softHandle.value) await destroySoft()
  if (remuxActive.value) await destroyRemux()
  // 字幕 cue 与起播并行预取：原生路 openSource、软解路 AVPlayer 注册
  // 各有装载，唯独 L1 remux 路此前从不装载——预选字幕全程不显示
  // （2026-12-30 真机）。内嵌轨首次抽取可达 ~20 秒，越早发越好；
  // 最终走软解时叠层被 softActive 门住、多取一份走缓存，无害。
  void loadSubtitleCues()
  softFailReason.value = ''
  // remux 失败原因留给诊断区/data-remux-fail 读：同一版本回落重入 playSource 时
  // 不清（清了一进 playSource 就把刚记下的中途/停滞原因抹掉），换版本才清。
  if (remuxFailedFor.value !== source.Id) remuxFailReason.value = ''
  const v = verdict ?? probeDecodeSync(source)
  // 音频转码兜底（2026-12-08 用户亲点“开”）：只坏音频（画面能解）
  // 时，服务端转码源（HLS：画面原码 + AAC）优先于 wasm 软解——
  // 软解 1080p 在 iOS 上是半速的根因，硬解才有满速。门禁按视频
  // “编码”可转码判断，不按 verdict.badVideo：Safari 对 MKV 容器
  // 的 canPlayType 恒回 ""，badVideo 会把所有 MKV 都判坏、转码
  // 分支永假（2026-12-08 真机事故）。画面也坏时不适用（转码源
  // 不转视频），维持原路；浏览器播不了 HLS 或转码源探测未过时
  // findAudioTranscodeAlt 返回 null，同样维持原路。
  const alt =
    verdict?.status === 'unsupported' && verdict.badAudio && isVideoTranscodeable(source)
      ? findAudioTranscodeAlt(
          playbackInfo.value?.MediaSources,
          verdictCache.value,
          canPlayHlsNatively(videoEl.value),
        )
      : null
  const mseSupported = probeMseSeekSupport(source).supported
  // 软解开关与 L1 remux 灰度开关并行读（都只是 JSON 布尔，5s 超时按关）；
  // remux 开关关时绝不碰 mediabunny chunk，行为与改造前逐字一致。
  const [enabled, remuxEnabled] = await Promise.all([
    fetchSoftDecodeEnabled(),
    fetchRemuxEnabled(),
  ])
  if (staleRun()) return
  const remuxCap =
    remuxEnabled && remuxFailedFor.value !== source.Id
      ? canRemuxLossless(source, detectRemuxCaps())
      : { capable: false, reason: '' }
  const route = decidePlayRoute({
    container: source.Container || '',
    videoCodec: normalizeVideoCodec(videoStreamOf(source)?.Codec || ''),
    verdict,
    atSeconds,
    softFailed: softFailedFor.value === source.Id,
    softEnabled: enabled,
    mseSeekSupported: mseSupported,
    is4k: softDecodeResolutionGate(source, true).blocked,
    hasTranscodeAlt: !!alt,
    remuxEnabled,
    remuxCapable: remuxCap.capable,
  })
  for (const step of route) {
    if (staleRun()) return
    if (step === 'transcode-alt' && alt) {
      await openSource(alt, atSeconds)
      return
    }
    if (step === 'remux' && (await startRemux(source, atSeconds))) return
    if (staleRun()) return
    if (step === 'soft' && (await startSoftDecode(source, verdict!, atSeconds))) return
    if (staleRun()) return
    if (step === 'soft-force' && (await startSoftDecode(source, v, atSeconds, { force: true }))) {
      return
    }
    if (staleRun()) return
    if (step === 'mse-seek' && (await startMseSeekRoute(source, atSeconds))) return
    if (staleRun()) return
    if (step === 'native') {
      await openSource(source, atSeconds)
      return
    }
    if (step === 'card') {
      showDecodeUnsupported(source, v)
      return
    }
  }
}

/** 销毁软解实例（切版本/回落/卸载时调用），失败不影响回落。 */
async function destroySoft(): Promise<void> {
  stopNoAudioWatch()
  const h = softHandle.value
  softHandle.value = null
  softStarting.value = false
  softSeeking.value = false
  softPipeline.value = ''
  if (!h) return
  try {
    await h.destroy()
  } catch {
    /* 销毁失败不影响回落 */
  }
}

/** 销毁 L1 remux 实例（切版本/失败回落/卸载时调用），失败不影响回落。 */
async function destroyRemux(): Promise<void> {
  resetRemuxStallWatch()
  try {
    remuxAbort?.abort()
  } catch {
    /* 忽略 */
  }
  remuxAbort = null
  const h = remuxHandle.value
  remuxHandle.value = null
  remuxStarting.value = false
  remuxSeeking.value = false
  if (!h) return
  try {
    await h.destroy()
  } catch {
    /* 销毁失败不影响回落 */
  }
}

/**
 * P1-4：从媒体源已知规格推送 remux 起播超时的场景提示（宽/高/总码率）。
 * 4K（长边 ≥ 3840 或高 ≥ 2160）或总码率 ≥ 20 Mbps 时，mseRemuxPlayer 会把
 * 起播超时从 30s 放宽到 60s；音轨需 WASM 转码的判定在它拿到真实轨信息后再放宽。
 */
function remuxMediaHintOf(source: EmbyMediaSource): {
  width?: number | null
  height?: number | null
  bitrate?: number | null
} {
  const streams = Array.isArray(source.MediaStreams) ? source.MediaStreams : []
  let width: number | null = null
  let height: number | null = null
  let streamBitrate: number | null = null
  for (const s of streams) {
    if ((s.Type || '').toLowerCase() !== 'video') continue
    if (typeof s.Width === 'number' && s.Width > 0) width = s.Width
    if (typeof s.Height === 'number' && s.Height > 0) height = s.Height
    if (typeof s.BitRate === 'number' && s.BitRate > 0) streamBitrate = s.BitRate
    break
  }
  const bitrate =
    typeof source.Bitrate === 'number' && source.Bitrate > 0 ? source.Bitrate : streamBitrate
  return { width, height, bitrate }
}

/**
 * L1 无损 remux 起播（Phase 1）：mediabunny 动态分包只在这里按需加载。
 * 成功返回 true（画面由自有 <video> + MSE 承载，音量/画中画/iOS 全屏/
 * 倍速/一起看自然可用）；起播阶段失败先清理干净，返回 false 让路由继续
 * 走原路（soft-force / soft / card）。
 */
async function startRemux(source: EmbyMediaSource, atSeconds: number): Promise<boolean> {
  if (remuxFailedFor.value === source.Id) return false
  const v = videoEl.value
  if (!v) return false
  // 取流地址与软解同一套中继裁决：优先同条目中继兄弟源，否则选中源原地址；
  // 直链变体标记机械换中继变体（fetch 读不到跨源 302 直链）。
  const rawUrl =
    pickSoftRelayUrl(playbackInfo.value?.MediaSources, source.Id) ||
    source.DirectStreamUrl ||
    ''
  if (!rawUrl) return false
  if (softHandle.value) await destroySoft()
  remuxAttemptStartedAt = Date.now()
  armStallWatchResetForRemux()
  const abort = new AbortController()
  try {
    remuxAbort?.abort()
  } catch {
    /* 忽略 */
  }
  remuxAbort = abort
  remuxStarting.value = true
  lastPipelineLabel.value = '无损 remux'
  phase.value = 'preparing'
  prepStepIndex.value = 2
  prepSlow.value = false
  window.clearTimeout(probeTimer)
  window.clearTimeout(probeTimer2)
  probeTimer = window.setTimeout(() => {
    if (phase.value === 'preparing' && !remuxHandle.value) prepSlow.value = true
  }, 12000)
  streamSign.value = streamSignFromUrl(rawUrl)
  streamRanges.value = []
  try {
    const handle = await createMseRemuxPlayer({
      video: v,
      url: rawUrl,
      startSeconds: atSeconds,
      durationHint:
        typeof source.RunTimeTicks === 'number' && source.RunTimeTicks > 0
          ? source.RunTimeTicks / 10000000
          : duration.value || 0,
      mediaHint: remuxMediaHintOf(source),
      signal: abort.signal,
      hooks: {
        onError: (message: string) => {
          void onRemuxMidError(source, message)
        },
        onSeekingChange: (seeking: boolean) => {
          remuxSeeking.value = seeking
        },
      },
    })
    if (abort.signal.aborted || remuxAbort !== abort || currentSource.value?.Id !== source.Id) {
      await handle.destroy()
      return false
    }
    remuxStarting.value = false
    remuxHandle.value = handle
    window.clearTimeout(probeTimer)
    prepSlow.value = false
    if (phase.value === 'preparing') {
      phase.value = 'playing'
      prepStepIndex.value = 3
      pokeControls()
    }
    applyEffectiveRate()
    // L1 remux 播后停滞看门狗（M4）：起播成功即武装（onVideoPlaying 也会补）
    armRemuxStallWatch()
    return true
  } catch (e) {
    if (remuxAbort === abort) remuxStarting.value = false
    window.clearTimeout(probeTimer)
    if (abort.signal.aborted) return false
    const reason = e instanceof Error ? e.message : String(e)
    noteRemuxFallback('start', reason, source)
    remuxFailedFor.value = source.Id
    // 清理可能残留的 src（createMseRemuxPlayer 内部已 teardown；这里只兜底）
    try {
      if (v.src.startsWith('blob:')) {
        v.removeAttribute('src')
        v.load()
      }
    } catch {
      /* 忽略 */
    }
    return false
  }
}

/** 原生断流看门狗在 remux 起播前清掉，避免旧看门狗拿 videoEl 误判。 */
function armStallWatchResetForRemux(): void {
  resetStallWatch()
  resetRemuxStallWatch()
  nativeDriver?.cancel()
}

/**
 * remux 回落记录（H1）：写阶段 + 原因（诊断区行 / data-remux-fail 属性），并打一条
 * 精简结构化 console.warn（错误阶段、条目/媒体源 id、耗时、已拉取状态、UA 概要）。
 * 上报口子核查（2026-12-30，P1-4）：后端没有客户端事件/播放错误上报端点；
 * /emby/Sessions/Playing[/Progress][/Stopped] 只消费标准 Emby 字段
 * （ItemId / PositionTicks / PlayMethod / IsPaused / MediaSourceId / PlaySessionId），
 * 未知字段不落库也不报错——把 remuxFailReason 硬塞进去既不生效还会污染会话/断点，
 * 故不硬塞未知字段；结构化诊断日志 + data-remux-fail + 诊断区行就是当前全部可见面。
 */
function noteRemuxFallback(
  stage: RemuxFailStage,
  reason: string,
  source?: EmbyMediaSource | null,
): void {
  remuxFailStage = stage
  remuxFailReason.value = reason
  const v = videoEl.value
  const summary = summarizeRemuxFailure({
    stage,
    reason,
    itemId: itemId.value || item.value?.Id || '',
    mediaSourceId: source?.Id || '',
    elapsedMs: remuxAttemptStartedAt > 0 ? Date.now() - remuxAttemptStartedAt : 0,
    video: {
      buffered: v ? v.buffered : null,
      readyState: v ? v.readyState : undefined,
      networkState: v ? v.networkState : undefined,
      currentTime: v ? v.currentTime : NaN,
      duration: v ? v.duration : NaN,
    },
    userAgent: typeof navigator !== 'undefined' ? navigator.userAgent : '',
  })
  console.warn(`[remux] ${summary.text}`, summary.data)
}

/** L1 remux 播起来之后的中途失败：干净销毁并无缝回落到现有 libmedia / 原路由。 */
async function onRemuxMidError(
  source: EmbyMediaSource,
  message: string,
  stage: RemuxFailStage = 'mid',
): Promise<void> {
  if (currentSource.value?.Id !== source.Id) return
  if (phase.value !== 'playing' && phase.value !== 'preparing') return
  noteRemuxFallback(stage, message, source)
  remuxFailedFor.value = source.Id
  const at =
    (Number.isFinite(videoEl.value?.currentTime) ? videoEl.value?.currentTime : 0) ||
    currentTime.value ||
    0
  await destroyRemux()
  await playSource(source, at)
}

/** 原生 <video> seek 看门狗驱动（utils/nativeSeek）：组件生命
 * 周期内单例，绑同一个 <video> 元素；切源/切软解时 cancel 掉
 * 在飞 seek，免得它拿旧目标在新源上判失败 */
let nativeDriver: NativeSeekDriver | null = null
function ensureNativeDriver(): NativeSeekDriver | null {
  const v = videoEl.value
  if (!v) return null
  if (!nativeDriver) {
    nativeDriver = createNativeSeekDriver(v, {
      onSeekingChange: (seeking: boolean) => {
        nativeSeeking.value = seeking
      },
      onSeekFailed: async (_message: string, actualSeconds: number, targetSeconds: number) => {
        // 原生 seek 看门狗判失败：显示时间先 snap 回 video 的真
        // 实位置（去掉提交时的乐观值假死）。零帧、无缓冲、无
        // video.error 的停滞多半是容器 demux 不了（Safari 对
        // MKV 静默卡住不报错）：先试一次强制软解，启动期
        // preparing 阶段也试，不等 phase 进 playing。
        nativeSeeking.value = false
        currentTime.value = actualSeconds
        const v0 = videoEl.value
        const src0 = currentSource.value
        if (v0 && src0) {
          const verdict0 = verdictCache.value.get(src0.Id) ?? probeDecodeSync(src0)
          const enabled = await fetchSoftDecodeEnabled()
          if (
            shouldRetrySoftOnNativeStall({
              container: src0.Container || '',
              verdict: verdict0,
              readyState: v0.readyState,
              bufferedLength: v0.buffered.length,
              hasVideoError: !!v0.error,
              currentTimeSeconds: actualSeconds,
              softFailed: softFailedFor.value === src0.Id,
              softEnabled: enabled,
              subsetOk: shouldSoftDecodeForce(src0, enabled),
            })
          ) {
            if (await startSoftDecode(src0, verdict0, targetSeconds, { force: true })) return
          }
        }
        // 保底链（utils/seekRecovery）：软解回落没接住时先重开
        // （延迟 seek 阶段重开到断点、再失败从头播），保底用尽
        // 才上错误页；preparing 阶段判死同样走保底，不静默停住。
        const src1 = currentSource.value
        if (src1) {
          const decision = nextSeekRecovery(seekRecoveryStage.value, targetSeconds)
          seekRecoveryStage.value = decision.stage
          if (decision.stage !== 'error') {
            if (decision.notice) showToast(decision.notice)
            softFailedFor.value = ''
            await playSource(src1, decision.atSeconds)
            return
          }
        }
        if (phase.value !== 'playing') return
        if (src1 && RISKY_CONTAINERS.has((src1.Container || '').toLowerCase())) {
          showDecodeUnsupported(src1, verdictCache.value.get(src1.Id) ?? probeDecodeSync(src1))
          return
        }
        noticeText.value =
          '跳转后一直没能继续播放（取流或解码卡住了）。点「再试一次」重新打开，或返回详情换个版本。'
        phase.value = 'error'
        // 第九轮 late-recovery：失败不再是终态——开始失败后观察
        // （本会话已恢复过一次时 begin 返回 false，错误页终态停住）
        lateRecovery.begin(targetSeconds, actualSeconds)
      },
      onGuardState: (state: string) => {
        seekGuardState.value = state
      },
    })
  }
  return nativeDriver
}
function onNativeSeeking(): void {
  nativeDriver?.notifySeeking()
}
function onNativeSeeked(): void {
  nativeDriver?.notifySeeked()
}

/** 软解外挂字幕轨：指定源的文本字幕（与原生 subtitleTracks 同源同筛） */
function softSubtitleTracksOf(source: EmbyMediaSource | null): SoftSubtitleTrack[] {
  return streamsOf(source)
    .filter((s) => s.Type === 'Subtitle' && s.IsTextSubtitleStream && s.DeliveryUrl)
    .map((s) => ({
      index: s.Index,
      url: s.DeliveryUrl || '',
      label: s.DisplayTitle || s.Language || `字幕 ${s.Index}`,
      language: s.Language,
    }))
}

/**
 * 软解实例构造共享实现（第十一轮抽出）：旧的软解起播与新的
 * MSE-seek 路由共用同一套构造＋钩子＋看门狗接线，只许一套
 * 软解实例。两条路的差别只在进入门控与失败收口，由调用方以
 * 回调传入：onStartFailure（构造抛错时调用，返回值即本函数
 * 返回值）、onMidError（播起来之后的中途失败时调用，实例已
 * 销毁）。失败收口绝不静默吞掉原因（2026-11-15 教训）。
 */
async function startSoftPlayerInstance(
  source: EmbyMediaSource,
  atSeconds: number,
  opts: {
    mse: boolean
    onStartFailure: () => boolean
    onMidError: () => void
  },
): Promise<boolean> {
  const container = softEl.value
  if (!container) return false
  // 先停掉原生 video（切版本时它可能还在播旧源），再建软解实例
  videoEl.value?.pause()
  // 切软解：原生 seek 看门狗若有在飞 seek，一并取消
  nativeDriver?.cancel()
  softFailedFor.value = source.Id
  phase.value = 'preparing'
  prepStepIndex.value = 2
  // 慢态口径与原生一致：12 秒还没出首帧就亮慢文案（字节数走
  // libmedia 真实计数，见 createSoftPlayer 的 onReceivedBytes）；
  // 失败判死由 createSoftPlayer 的起播守卫负责，这里不设 30 秒闸
  window.clearTimeout(probeTimer)
  window.clearTimeout(probeTimer2)
  probeTimer = window.setTimeout(() => {
    if (phase.value === 'preparing') prepSlow.value = true
  }, 12000)
  // 软解取流地址：优先同条目的中继兄弟源（本人转存副本等场景下，
  // 选中源是无 CORS 的直链、机械换标记又换到不可用的变体，只有
  // 清单里的中继兄弟源能出字节）；没有兄弟源时用选中源原地址，
  // 后续仍走 createSoftPlayer 内的 resolveSoftDecodeUrl 裁决。
  const url =
    pickSoftRelayUrl(playbackInfo.value?.MediaSources, source.Id) ||
    source.DirectStreamUrl ||
    ''
  let started = false
  let seekDone = false
  // 保底链 delayed-seek 阶段：断点 seek 不在首帧立刻下发，等时钟
  // 真走起来再下发（utils/seekRecovery，冷启动竞态推定）
  let pendingResumeAt = 0
  let pendingResumeSince = 0
  let pendingResumeTimer = 0
  const issuePendingResume = () => {
    if (!pendingResumeAt) return
    const target = pendingResumeAt
    pendingResumeAt = 0
    window.clearTimeout(pendingResumeTimer)
    void softHandle.value?.seek(target).catch(() => {})
  }
  // 先亮出软解容器再构造播放器（见 softStarting 注释：隐藏容器下
  // AVPlayer 渲染器按 0×0 初始化，只会黑屏）
  softStarting.value = true
  softPipeline.value = opts.mse ? 'mse' : 'wasm'
  lastPipelineLabel.value = opts.mse ? 'MSE软解' : 'wasm软解'
  // 诊断区流请求记录软解路同样记签发（旧口径只在原生 openSource
  // 记，软解判死时诊断行恒「流请求：—」，2026-12-12 真机误导）
  streamSign.value = streamSignFromUrl(url)
  streamRanges.value = []
  try {
    softHandle.value = await createSoftPlayer(
      container,
      url,
      {
        onFirstVideo: () => {
          window.clearTimeout(probeTimer)
          window.clearTimeout(probeTimer2)
          prepSlow.value = false
          const h = softHandle.value
          // 句柄未到也先撤卡：MSE 补发可能在 createSoftPlayer 还没
          // 返回（softHandle 未赋值）时就到达，旧代码 `if (!h) return`
          // 会把这次撤卡吞掉、卡继续挡画面；时长与起播定位只在句
          // 柄在位时做，未做的定位由后续的补发调用补上（seekDone
          // 未置位）。wasm 模式首帧总在句柄在位后才到，行为不变。
          if (h) {
            const d = h.durationSeconds()
            if (Number.isFinite(d) && d > 0) duration.value = d
            if (atSeconds > 0 && !seekDone) {
              seekDone = true
              if (seekRecoveryStage.value === 'delayed-seek') {
                pendingResumeAt = atSeconds
                pendingResumeSince = Date.now()
                pendingResumeTimer = window.setTimeout(issuePendingResume, 8000)
              } else {
                void h.seek(atSeconds).catch(() => {})
              }
            }
          }
          if (phase.value === 'preparing') {
            phase.value = 'playing'
            prepStepIndex.value = 3
            pokeControls()
          }
        },
        onFirstAudio: () => {
          firstAudioAt.value = Date.now()
          noAudioHeard = true
          audioBlocked.value = false
          console.info('[softDecode] firstAudioRendered')
        },
        onPlaying: () => {
          isPaused.value = false
          reportStartIfNeeded()
          wtBroadcast('play')
        },
        onPaused: () => {
          isPaused.value = true
          sendProgress(true)
          wtBroadcast('pause')
        },
        onTime: (s: number) => {
          currentTime.value = s
          if (
            pendingResumeAt &&
            shouldIssueResumeSeek(s, Date.now() - pendingResumeSince)
          ) {
            issuePendingResume()
          }
          saveResumeProgress()
          // 严禁仅凭 softAudioContextState() === 'running' 就撤钮：
          // startNoAudioWatch 在 wasm「上下文 running 但渲染 0 帧」时也会
          // 点亮常驻钮，那个状态恰是上下文 running——旧条件会让 onTime
          // 在 200ms 内把钮误熄。只有 wasm 管线真出声（noAudioHeard，
          // onFirstAudio 置位）才在这里撤钮；MSE 的撤钮只认 unlockAudio
          // 返回 'running'（手势里 player.resume() 真的解了静音）。
          if (audioBlocked.value && softPipeline.value === 'wasm' && noAudioHeard) {
            audioBlocked.value = false
          }
          const h = softHandle.value
          if (h) {
            const d = h.durationSeconds()
            if (Number.isFinite(d) && d > 0) duration.value = d
          }
        },
        onEnded: () => onEnded(),
        onError: (message: string) => {
          // 失败原因先记下（起播中/中途都记）：回落提示卡要带这句人话，
          // 不许再静默吞掉（2026-11-15 软解无声卡死教训）。
          softFailReason.value = humanizeSoftError(message)
          // 起播中的失败由调用方（playSource）决定回落，这里只处理
          // 播起来之后的中途失败：销毁实例、按调用方收口，只一次。
          if (!started) return
          if (phase.value !== 'playing' && phase.value !== 'preparing') return
          if (currentSource.value?.Id !== source.Id) return
          // 中途失败收口由调用方定（旧软解路回落提示卡、MSE-seek
          // 路上错误页）。都只落一次，不重试。
          void destroySoft().then(() => opts.onMidError())
        },
        onSeekingChange: (seeking: boolean) => {
          softSeeking.value = seeking
        },
        onGuardState: (state: string) => {
          seekGuardState.value = state
        },
        onAudioBlocked: () => {
          // iOS 把软解音频上下文拦在手势之外：toast 只提示 2.6 秒，
          // 常驻提示钮一直守到上下文真的 running（2026-12-11 真机
          // 复现：用户 30 秒无声离场，toast 早已消失）。点按处理
          // onSoftTap / 根节点点按里会补解锁。
          audioBlocked.value = true
          showToast('声音被浏览器拦住了，点一下画面恢复声音')
        },
        onSeekFailed: (_message: string, targetSeconds: number) => {
          // seek 看门狗判失败（自动重试后仍无结果）：先走保底链
          // （utils/seekRecovery：延迟 seek 重建 → 从头播放），
          // 保底用尽才上带「再试一次」的错误页。顺序不能反：卡死
          // 的解码器可能让 destroy() 一直不返回，先等销毁的话
          // 保底/错误页永远出不来（第五轮隐患收口）。
          if (!started) return
          if (phase.value !== 'playing' && phase.value !== 'preparing') return
          if (currentSource.value?.Id !== source.Id) return
          softSeeking.value = false
          const decision = nextSeekRecovery(seekRecoveryStage.value, targetSeconds)
          seekRecoveryStage.value = decision.stage
          if (decision.stage === 'error') {
            noticeText.value =
              '跳转后一直没能继续播放（取流或解码卡住了）。点「再试一次」重新打开，或返回详情换个版本。'
            phase.value = 'error'
            void destroySoft()
            return
          }
          if (decision.notice) showToast(decision.notice)
          void destroySoft().then(async () => {
            softFailedFor.value = ''
            await playSource(source, decision.atSeconds)
          })
        },
      },
      {
        ext: (source.Container || '').toLowerCase() || undefined,
        mse: opts.mse,
        // 软解字幕：当前源的文本字幕轨（与原生 <track> 同源）＋当前
        // 主/副选择与延时，起播即带上；运行中改选走 handle 同步
        subtitles: softSubtitleTracksOf(source),
        subtitlePrimary: primarySub.value,
        subtitleSecondary: secondarySub.value,
        subtitleDelayMs: subtitleDelayMs.value,
        onReceivedBytes: (bytes: number) => {
          prepReceivedBytes.value = bytes
        },
      },
    )
  } catch (e) {
    // createSoftPlayer 的 failOnce 已先把原因递到 onError；这里兜底
    // （如构造本身抛错、onError 没机会触发的情形），保证卡上有原因。
    if (!softFailReason.value) {
      softFailReason.value = humanizeSoftError(
        e instanceof Error ? e.message : String(e),
      )
    }
    softHandle.value = null
    softStarting.value = false
    softPipeline.value = ''
    // 构造失败收口由调用方定（旧软解路：MSE 试播回落 4K 提示卡
    // 返回 true＝已处理，普通软解返回 false；MSE-seek 路返回
    // false，调用方回落原生）。实例已由 createSoftPlayer 内部销毁。
    return opts.onStartFailure()
  }
  // 实例已接管 softActive，起播中标记可以撤了
  softStarting.value = false
  // load() 已返回：容器分析完成，准备卡阶段切「正在分析容器」
  softLoadDone.value = true
  started = true
  // wasm 管线起播：启动无声守望（MSE 音频走 <video>，不守）
  if (!opts.mse) startNoAudioWatch()
  return true
}

/**
 * 站内软解起播：开关关、编解码不在子集里、本版本已失败过，三者任一
 * 命中即返回 false（调用方按现行路径走）。起播成功返回 true；起播中
 * 的任何失败（wasm 拉不到、分析失败、超时）由 createSoftPlayer 内部
 * 销毁实例，这里只记失败版本、返回 false——调用方回落解码提示卡，
 * 不重试、不黑屏。
 */
async function startSoftDecode(
  source: EmbyMediaSource,
  verdict: DecodeVerdict,
  atSeconds: number,
  opts: { force?: boolean } = {},
): Promise<boolean> {
  if (softFailedFor.value === source.Id) return false
  const container = softEl.value
  if (!container) return false
  const enabled = await fetchSoftDecodeEnabled()
  // force（原生 code=4 回落）：探测结论已被原生真错误证伪，不再
  // 信 verdict.status，只看开关与 wasm 子集；其余（4K 护栏、失败
  // 守卫）都在下面照常把关。
  if (
    opts.force
      ? !shouldSoftDecodeForce(source, enabled)
      : !shouldSoftDecode(verdict, source, enabled)
  )
    return false
  // 4K 分流：4K HEVC 纯 wasm 解码在 iOS Safari 上内存爆掉、页面被
  // 系统反复杀（2026-11-17 事故，阈值口径见 softDecode.ts 的
  // softDecodeResolutionGate，用所选源视频流的实际宽高）。达 4K 线
  // 的源第一顺位走 MSE 原生管线：先按真实参数做 MSE 预检（移植
  // 探针页 #279 已真机验通的闸门），过检才以 checkUseMSE 改判
  // 构造试播（帧交系统播、不进页面内存）；预检不过/开关关，维持
  // #260 行为——不实例化 AVPlayer、直接出提示卡，返回 true 表示
  // 已处理。MSE 起播失败（含被否回解码管线的看门狗判失败）的
  // 回落也在下面 catch 与 onError 里接回同一张提示卡，只试一次。
  // WebCodecs 硬解尝试（#261）已被真机证明照样崩页，整段退役。
  let mseAttempt = false
  if (softDecodeResolutionGate(source, true).blocked) {
    const mseSupported = SOFTDECODE_MSE_ENABLED
      ? probeSoftMseSupport(source).supported
      : false
    if (
      softDecodePipelineDecision(source, true, {
        enabled: SOFTDECODE_MSE_ENABLED,
        supported: mseSupported,
      }).pipeline === 'mse'
    ) {
      mseAttempt = true
    } else {
      showSoft4kBlocked(source, verdict)
      return true
    }
  }
  return startSoftPlayerInstance(source, atSeconds, {
    mse: mseAttempt,
    onStartFailure: () => {
      if (mseAttempt) {
        // MSE 试播起播失败：实例已由 createSoftPlayer 内部销毁，这里
        // 直接回落 #260 的 4K 提示卡（返回 true＝已处理），不让调用
        // 方再走原生试播，不重试。
        showSoft4kBlocked(source, verdict)
        return true
      }
      return false
    },
    onMidError: () => {
      // MSE 试播的会话报错回落 #260 的 4K 提示卡；普通软解照旧
      // 回落解码提示卡。都只落一次，不重试。
      mseAttempt
        ? showSoft4kBlocked(source, verdict)
        : showDecodeUnsupported(source, verdict)
    },
  })
}

/**
 * MSE 精确取簇起播（第十一轮）：探测说「解不了」时走旧软解路；
 * 探测没说解不了、但容器是 mkv 且本机 MSE+HEVC 通时，原生
 * <video> 的冷跳是顺序扫描（十轮诊断定案），改走 AVPlayer MSE
 * 管线（libmedia demuxer 按 Cues 跳簇）。起播失败返回 false，
 * 由 playSource 路由的下一步收口（风险容器软解/提示卡，非风险
 * 容器原生）；中途失败上带「再试一次」的错误页。
 */
async function startMseSeekRoute(source: EmbyMediaSource, atSeconds: number): Promise<boolean> {
  if (softFailedFor.value === source.Id) return false
  const container = softEl.value
  if (!container) return false
  if (!(await fetchSoftDecodeEnabled())) return false
  if (!shouldMseSeekRoute(source, probeMseSeekSupport(source).supported)) return false
  return startSoftPlayerInstance(source, atSeconds, {
    mse: true,
    onStartFailure: () => false,
    onMidError: () => {
      // 播起来之后的中途失败：与 seek 看门狗判失败同款错误页，
      // retry 会重建播放器重新打开。
      noticeText.value =
        '跳转后一直没能继续播放（取流或解码卡住了）。点「再试一次」重新打开，或返回详情换个版本。'
      phase.value = 'error'
    },
  })
}

/** 把 PlaybackInfo 里的每个版本都探一遍，结果进缓存（设置面板给版本标「浏览器解不了」也用它） */
async function probeAllSources(sources: EmbyMediaSource[]): Promise<void> {
  await Promise.all(
    sources.map(async (s) => {
      if (!verdictCache.value.has(s.Id)) {
        verdictCache.value.set(s.Id, await probeDecode(s))
      }
    }),
  )
}

/** 解码提示文案：点名解不了的编码，再给真实出路，不让用户去「稍后再试」 */
function decodeNoticeText(verdict: DecodeVerdict, hasAlt: boolean): string {
  let head: string
  if (verdict.badVideo && verdict.badAudio) {
    head = `这集的画面是 ${verdict.videoName} 编码、声音是 ${verdict.audioName} 编码，你现在用的浏览器这两个都解不了。`
  } else if (verdict.badVideo) {
    head = `这集的画面是 ${verdict.videoName} 编码，你现在用的浏览器没有这个解码能力，网页里放不出画面。`
  } else if (verdict.badAudio) {
    head = `这集的声音是 ${verdict.audioName} 编码，你现在用的浏览器解不了这个声音格式，播出来会没有声音。`
  } else {
    head = '这个版本用的编码，你现在用的浏览器解不了。'
  }
  const tail = hasAlt
    ? '不是源坏了，也不是网络问题，重试也不会变好。同片有其他版本是能播的，点下面按钮直接换过去；也可以回详情页用播放器 App（Infuse / SenPlayer / VidHub）打开，App 自带解码，这个版本能直接播。'
    : '不是源坏了，也不是网络问题，重试也不会变好。回详情页看看有没有其他能播的版本，或者用播放器 App（Infuse / SenPlayer / VidHub）打开，App 自带解码，这个版本能直接播。'
  return head + tail
}

/** 提示卡上的可换版本：探测结论为 supported，且 HLS 源只在浏览器
    能原生播 HLS 时才算（Chrome 上切过去只会撞 HLS 不支持卡）。
    两张提示卡（解码不支持 / 4K 软解拦截）共用。 */
function findPlayableAlt(excludeId: string): EmbyMediaSource | null {
  const canHls = canPlayHlsNatively(videoEl.value)
  return (
    (playbackInfo.value?.MediaSources || []).find(
      (s) =>
        s.Id !== excludeId &&
        verdictCache.value.get(s.Id)?.status === 'supported' &&
        !(isHlsUrl(s.DirectStreamUrl) && !canHls),
    ) || null
  )
}

function showDecodeUnsupported(source: EmbyMediaSource, verdict: DecodeVerdict): void {
  // 先找探测通过的其他版本（转码源也在内：其 DirectStreamUrl 是
  // .m3u8，浏览器播不了 HLS 时 findPlayableAlt 会把它排除）。
  const alt = findPlayableAlt(source.Id)
  decodeVerdict.value = verdict
  decodeAlt.value = alt || null
  noticeText.value = decodeNoticeText(verdict, !!alt)
  phase.value = 'unsupported'
}

/** 4K 软解护栏命中：与解码提示卡同一套样式与出路（能播的替代版本/
    返回详情），正文换成护栏的人话文案，不让用户对着崩溃页循环重进 */
function showSoft4kBlocked(source: EmbyMediaSource, verdict: DecodeVerdict): void {
  // 4K 被拦截时同样找可播版本（与 showDecodeUnsupported 共用 helper，
  // HLS 源只在浏览器能原生播 HLS 时才算）。
  const alt = findPlayableAlt(source.Id)
  decodeVerdict.value = verdict
  decodeAlt.value = alt || null
  // 文案按设备分流（Check 批 D 第 19 项）：桌面端不说“手机浏览器”。
  noticeText.value = soft4kBlockMessage(detectDevice().platform)
  phase.value = 'unsupported'
}

async function switchToAlt(): Promise<void> {
  const alt = decodeAlt.value
  if (!alt) return
  await onSelectSource(alt.Id)
}

/**
 * 失败分流：先看解码探测结论——探明解不了的走解码提示卡，
 * 不再只按容器名猜（MP4 里装 HEVC+AC3 以前会被误报成「源不可用」）。
 */
function failWithDiagnosis(source: EmbyMediaSource, why: string): void {
  const verdict = verdictCache.value.get(source.Id) || probeDecodeSync(source)
  if (verdict.status === 'unsupported' && (verdict.badVideo || verdict.badAudio)) {
    showDecodeUnsupported(source, verdict)
    return
  }
  failByContainer(source, why)
}

function failByContainer(source: EmbyMediaSource, why: string): void {
  decodeVerdict.value = null
  decodeAlt.value = null
  const container = (source.Container || '').toLowerCase()
  if (RISKY_CONTAINERS.has(container)) {
    noticeText.value = `这是 ${container.toUpperCase()} 容器，浏览器内核解不了（${why}）。用第三方播放器（Infuse / SenPlayer 等）打开同一集就能播。`
    phase.value = 'unsupported'
  } else {
    noticeText.value = `视频加载失败（${why}），可能是源暂时不可用，稍后再试。`
    phase.value = 'error'
  }
}

async function retry(): Promise<void> {
  // 用户明确点「再试一次」：先停掉可能还在跑的等转存循环（新一轮
  // 等待预算重置），再清软解失败标记，给软解一次新的尝试机会；
  // 失败本身仍只回落一次，不会自动重试循环。
  stopWait(true)
  await destroySoft()
  softFailedFor.value = ''
  playbackInfo.value = null
  // 手动重试也给断流自动重连一次新额度
  stallAttempts = 0
  await start(false)
}

/** 取播放信息（带瞬态重试）：断网抖动、网关 502/503 这类一次就
 * 判死的旧行为，在电梯/地铁里就是把用户踢出播放（2026-12-14
 * 「不太稳定」的用户反馈）。最多再试 2 次（400/800ms 退避），
 * 4xx 门禁类错误不重试，一次说清楚。 */
async function fetchPlaybackInfoResilient(
  itemId: string,
  line?: string,
): Promise<PlaybackInfoResult> {
  let attempt = 0
  for (;;) {
    try {
      return await fetchPlaybackInfo(itemId, line)
    } catch (e) {
      if (attempt >= PLAYBACK_INFO_MAX_RETRIES || !isTransientPlaybackError(e)) throw e
      await sleep(playbackRetryDelayMs(attempt))
      attempt += 1
    }
  }
}

// ---------- video 事件 ----------

function onLoadedMetadata(): void {
  const v = videoEl.value
  if (!v) return
  syncVolumeFromVideo()
  if (v.videoWidth > 0 && v.videoHeight > 0) {
    videoAspect.value = v.videoWidth / v.videoHeight
  }
  window.clearTimeout(probeTimer)
  window.clearTimeout(probeTimer2)
  window.clearInterval(prepByteTimer)
  prepSlow.value = false
  // 总时长：增长中的 HLS 清单无 ENDLIST 时 Safari 报 v.duration
  // 为 Infinity（真值，|| 回退永不触发），formatClock(Infinity)
  // 归零 → 0:00（2026-12-08《古乐风华录》S01E01 一案）；只在
  // 有限正数时用浏览器值，否则回退库里已知时长。
  const d = v.duration
  duration.value = Number.isFinite(d) && d > 0 ? d : ticksToSeconds(item.value?.RunTimeTicks)
  if (phase.value === 'preparing') prepStepIndex.value = 3
}
function onVideoWaiting(): void {
  buffering.value = true
  // 缓冲从哪一刻算：到这一刻起 12 秒内视频时间没往前走就判断流
  const v = videoEl.value
  if (v) {
    stallLastTime = v.currentTime || 0
    stallProgressAt = Date.now()
  }
  armStallWatch()
}
function onVideoPlaying(): void {
  buffering.value = false
  // 持续看门：不靠 waiting 事件单点武装（Chrome/Safari 在某些
  // Range 连接僵住时不再补发 waiting，看门狗就永远不会起步——
  // 2026-12-14 首次复测：断流后时间停了 45 秒却没有重连）
  armStallWatch()
}

/** 缓冲看门狗：播放中「时间不往前走 + 仍在等数据」持续 12 秒才算
 *  断流（真机弱网下正常的 1–3 秒缓冲不打扰），交给
 *  recoverNativeStream 刷新直链。软解/暂停/定位中不插手。 */
function armStallWatch(): void {
  if (stallWatchTimer !== undefined) return
  const v = videoEl.value
  if (!v || softHandle.value) return
  // L1 remux：不跑原生断流重连（remux 不重取直链），改走专门的 remux 停滞看门狗（M4）
  if (remuxActive.value) {
    armRemuxStallWatch()
    return
  }
  if (!stallProgressAt) {
    stallLastTime = v.currentTime || 0
    stallProgressAt = Date.now()
  }
  stallWatchTimer = window.setInterval(() => {
    const el = videoEl.value
    if (!el || softHandle.value || remuxActive.value || phase.value !== 'playing' || el.paused || el.ended) {
      resetStallWatch()
      return
    }
    // 定位在飞时进度不动是正常的，不算断流
    if (seeking.value || remuxSeeking.value || nativeSeeking.value) {
      stallLastTime = el.currentTime || 0
      stallProgressAt = Date.now()
      return
    }
    if (el.currentTime > stallLastTime + 0.25) {
      stallLastTime = el.currentTime
      stallProgressAt = Date.now()
      if (el.readyState >= 3 && !el.seeking) buffering.value = false
      return
    }
    if (Date.now() - stallProgressAt < NATIVE_STALL_MS) return
    void recoverNativeStream('卡住了')
  }, NATIVE_STALL_TICK_MS)
}
function resetStallWatch(): void {
  if (stallWatchTimer !== undefined) {
    window.clearInterval(stallWatchTimer)
    stallWatchTimer = undefined
  }
  stallProgressAt = 0
}

// ---------- L1 remux 播后停滞看门狗（M4） ----------
// 旧 armStallWatch 在 remuxActive 时直接放弃，remux 播起来后中途僵住（数据不再
// 推进但也不报错）没有任何抓手。这里另起一套：非暂停、未结束、未拖动/定位状态下
// video.currentTime 连续 15 秒不前进 → 干净 onRemuxMidError 回落软解（附明确
// remuxFailReason）。暂停/结束/销毁/拖动时清掉定时器，避免误判。
const REMUX_STALL_MS = 15000
const REMUX_STALL_TICK_MS = 3000
let remuxStallTimer: number | undefined
let remuxStallLastTime = 0
let remuxStallSince = 0

function resetRemuxStallWatch(): void {
  if (remuxStallTimer !== undefined) {
    window.clearInterval(remuxStallTimer)
    remuxStallTimer = undefined
  }
  remuxStallSince = 0
}

function armRemuxStallWatch(): void {
  if (remuxStallTimer !== undefined) return
  if (!remuxActive.value || softHandle.value) return
  const v = videoEl.value
  if (!v) return
  remuxStallLastTime = v.currentTime || 0
  remuxStallSince = Date.now()
  remuxStallTimer = window.setInterval(() => {
    const el = videoEl.value
    const source = currentSource.value
    if (
      !el ||
      !remuxActive.value ||
      !source ||
      phase.value !== 'playing' ||
      el.paused ||
      el.ended
    ) {
      // 暂停 / 播完 / 切走 / 销毁：清掉定时器，等下次 playing 再武装
      resetRemuxStallWatch()
      return
    }
    if (
      seeking.value ||
      seekDragging.value ||
      remuxSeeking.value ||
      nativeSeeking.value ||
      el.seeking
    ) {
      // 拖动/定位在飞时进度不动是正常的：重置计时
      remuxStallLastTime = el.currentTime || 0
      remuxStallSince = Date.now()
      return
    }
    if (Math.abs(el.currentTime - remuxStallLastTime) > 0.25) {
      // 前进都算有进展；一起看对齐向后跳也一样（abs 防倒退后被误判停滞）
      remuxStallLastTime = el.currentTime
      remuxStallSince = Date.now()
      return
    }
    if (Date.now() - remuxStallSince < REMUX_STALL_MS) return
    const stalledSec = Math.round(REMUX_STALL_MS / 1000)
    resetRemuxStallWatch()
    void onRemuxMidError(source, `remux 播放停滞超过 ${stalledSec}s`, 'stall')
  }, REMUX_STALL_TICK_MS)
}

/** 断流/网络错误自动恢复：保留播放进度、重取直链、原进度续播。
 *  返回 true 表示已经接手恢复（调用方不要再走报错页）。 */
async function recoverNativeStream(reason: string): Promise<boolean> {
  if (stallReconnecting) return true
  if (softHandle.value || remuxActive.value || !item.value) return false
  const v = videoEl.value
  if (!v) return false
  resetStallWatch()
  if (stallAttempts >= NATIVE_STALL_MAX_RECONNECTS) {
    // 额度用完：不再默默转圈（用户只看到一个永久卡住的画面），改成
    // 带「再试一次」的错误页，重试会从本地断点继续，不回到开头
    buffering.value = false
    noticeText.value = `网络连接不稳定，画面${reason}了。点「再试一次」会从刚才的位置继续。`
    phase.value = 'error'
    return false
  }
  stallAttempts += 1
  stallReconnecting = true
  let recovered = false
  const at = (v.currentTime || 0) > 0.5 ? v.currentTime : currentTime.value
  showToast(`网络抖动，正在从 ${formatClock(at)} 重连（第 ${stallAttempts} 次）…`)
  try {
    // 直链可能是带签名的短时地址：必须重取一次 PlaybackInfo 拿新链接
    playbackInfo.value = null
    const info = await fetchPlaybackInfoResilient(item.value.Id, lineBase.value || undefined)
    playbackInfo.value = info
    const wanted = currentSource.value?.Id || String(route.query.ms || '') || undefined
    const source = pickSource(info, wanted)
    if (!source?.DirectStreamUrl) {
      showToast('重新连接时服务器没有下发地址，点「再试一次」重试')
      return false
    }
    currentSource.value = source
    phase.value = 'preparing'
    prepStepIndex.value = 2
    await openSource(source, at)
    recovered = true
    return true
  } catch {
    showToast('重新连接失败，点「再试一次」重试')
    return false
  } finally {
    stallReconnecting = false
    // 本轮没接上（比如还在隧道里）：重新武装看门狗，给下一次自动
    // 重连机会；额度用完时 recoverNativeStream 开头就把话说清楚。
    if (!recovered && phase.value === 'playing') {
      stallProgressAt = 0
      armStallWatch()
    }
  }
}
function onCanPlay(): void {
  buffering.value = false
  armStallWatch()
  window.clearTimeout(probeTimer)
  window.clearTimeout(probeTimer2)
  window.clearInterval(prepByteTimer)
  prepSlow.value = false
  if (phase.value === 'preparing') {
    phase.value = 'playing'
    pokeControls()
  }
  wtConsumeAlign()
}
/** 内容帧率：优先媒体流 FrameRate（探测已采），没有用 rVFC 实测兜底 */
function contentFps(): number | null {
  const fr = videoStreamOf(currentSource.value)?.FrameRate
  if (typeof fr === 'number' && fr > 0) return fr
  return measuredFps.value
}

/** 当前应生效的微调因子：开关开＋原生管线＋不在一起看房间（同步
    引擎代管倍速时不插手）＋接近整除，才不是 1 */
function currentMicroFactor(): number {
  if (!microRateMatch.value || softHandle.value || wtInRoom.value) return 1
  const hz = displayHz.value
  const fps = contentFps()
  if (!hz || !fps) return 1
  return microRateFactor(hz, fps) ?? 1
}

/** 原生管线实际速率＝用户倍速 × 微调因子；软解管线不微调（P2） */
function applyEffectiveRate(): void {
  const factor = currentMicroFactor()
  appliedMicroFactor.value = factor
  const v = videoEl.value
  if (v && !softHandle.value) v.playbackRate = rate.value * factor
}

/**
 * rVFC 帧同步循环（原生/MSE 路径）：回调跟视频帧走、不钉面板高刷，
 * 进度条/时间随帧更新（控制层隐藏时降到 5Hz 省电）；原生字幕走
 * 平台 ::cue 本就帧同步，不经这里。无 rVFC 的浏览器不启动，
 * timeupdate 兜底（onTimeUpdate 内判 rvfcHandle）。
 */
function startFrameSync(): void {
  const v = videoEl.value
  if (!v || rvfcHandle !== null || !supportsRVFC(v)) return
  const rvfc = v as HTMLVideoElement & {
    requestVideoFrameCallback: (
      cb: (now: number, meta: VideoFrameMetadata) => void,
    ) => number
  }
  const tick = (_now: number, meta: VideoFrameMetadata) => {
    rvfcHandle = null
    if (softHandle.value || v.paused || v.ended) return
    frameTracker.feed(meta)
    rvfcFrameCount++
    if (rvfcFrameCount % 30 === 0) {
      const fps = frameTracker.measuredContentFps()
      if (fps) measuredFps.value = fps
      // 实测帧率/刷新率就绪后微调因子可能才算得出，周期性重估
      if (appliedMicroFactor.value === 1 && microRateMatch.value) applyEffectiveRate()
    }
    if (!seeking.value) {
      const t = performance.now()
      if (controlsVisible.value || t - lastRvfcUiAt >= 200) {
        lastRvfcUiAt = t
        currentTime.value = meta.mediaTime
      }
      saveResumeProgress()
    }
    rvfcHandle = rvfc.requestVideoFrameCallback(tick)
  }
  rvfcHandle = rvfc.requestVideoFrameCallback(tick)
}
function stopFrameSync(): void {
  const v = videoEl.value as
    | (HTMLVideoElement & { cancelVideoFrameCallback?: (h: number) => void })
    | null
  if (v && rvfcHandle !== null) v.cancelVideoFrameCallback?.(rvfcHandle)
  rvfcHandle = null
}

/** 帧同步诊断行：显示刷新率/内容帧率/整除判定/呈现与丢帧/微调状态 */
function frameSyncDiagLine(): string {
  const hz = displayHz.value
  const fps = contentFps()
  const hzPart = hz ? `${hz}Hz${displayHzLowerBound.value ? '（下限）' : ''}` : '—'
  const fpsPart = fps ? `${fps}fps` : '—'
  let judgePart = '未知'
  if (hz && fps) {
    const j = judgeDivisibility(hz, fps)
    judgePart = `${j.multiple}:1 ${j.verdict}`
  }
  const v = videoEl.value
  const q = v?.getVideoPlaybackQuality?.()
  const framePart = q
    ? `呈现 ${q.totalVideoFrames} 丢 ${q.droppedVideoFrames}`
    : `呈现 ${frameTracker.presentedFrames}`
  const microPart =
    appliedMicroFactor.value !== 1
      ? `微调 ×${appliedMicroFactor.value.toFixed(4)}`
      : microRateMatch.value
        ? '微调开（未对齐）'
        : '微调关'
  return `帧同步：显示 ${hzPart} · 内容 ${fpsPart} · ${judgePart} · ${framePart} · ${microPart}`
}

function onTimeUpdate(): void {
  const v = videoEl.value
  if (!v) return
  // 原生看门狗靠 timeupdate 喂到达/确认采样：拖动中也喂——在飞
  // 的上一笔 seek 若还没落定，采样不能断
  nativeDriver?.notifyTimeUpdate()
  if (seeking.value) return
  // rVFC 在跑时进度由帧回调驱动，timeupdate 只喂看门狗不重复写
  if (rvfcHandle !== null) return
  currentTime.value = v.currentTime || 0
  saveResumeProgress()
}
function onPlayEvent(): void {
  buffering.value = false
  nativeDriver?.notifyPlay()
  nativePausedAt = null
  isPaused.value = false
  startFrameSync()
  applyEffectiveRate()
  reportStartIfNeeded()
  wtBroadcast('play')
  // L1 remux 恢复播放：重新武装停滞看门狗（暂停时已清）
  if (remuxActive.value) armRemuxStallWatch()
}
function onPauseEvent(): void {
  buffering.value = false
  nativeDriver?.notifyPause()
  nativePausedAt = Date.now()
  isPaused.value = true
  stopFrameSync()
  resetRemuxStallWatch()
  sendProgress(true)
  wtBroadcast('pause')
}
function onEnded(): void {
  buffering.value = false
  stopFrameSync()
  resetRemuxStallWatch()
  sendStopped()
  // 播完了：断点记录作废，下次进同集从头开始。
  clearPlayResume()
  localResumeSeconds.value = 0
  if (autoPlayNext.value && nextEpisode.value) {
    showToast('已播完，自动接下一集')
    goEpisode(nextEpisode.value)
  }
}
async function onVideoError(): Promise<void> {
  const v = videoEl.value
  if (!v || phase.value === 'idle' || phase.value === 'loading') return
  // L1 remux 的 video 元素错误由 mseRemuxPlayer 自己收口（起播 reject / 中途 onError），
  // 不走原生重连或强制软解分支，避免双重回落。
  if (remuxActive.value) return
  // 网络错误（MEDIA_ERR_NETWORK）：断流/直链过期，先按原进度自动
  // 重连（最多 2 次），接不住才往错误页走（2026-12-14 用户反馈
  // 「不太稳定」：以前一次断流就是黑屏报错）。
  if (phase.value === 'playing' && v.error?.code === 2 && !softHandle.value) {
    if (await recoverNativeStream('断开')) return
  }
  // 刚换 src 的 800ms 内、或已经有可播数据时，error 多半是旧资源/轨道的
  // 迟报，不能拿它把正在播的画面打成错误页
  if (Date.now() - lastOpenAt < 800) return
  if (v.readyState >= 2) return
  const now = Date.now()
  if (now - lastVideoErrorAt < 600 && phase.value === 'preparing') return
  lastVideoErrorAt = now
  window.clearTimeout(probeTimer)
  window.clearTimeout(probeTimer2)
  window.clearInterval(prepByteTimer)
  const source = currentSource.value
  if (!source) return
  // 原生报源不支持（code=4）：探测结论已被真错误证伪（探测说能播、
  // 实际播不了，2026-12-11 真机 2160p HEVC MP4 一案）——不直接上
  // 错误页，先强制试一次软解（4K 走 MSE 试播、不过则 4K 提示卡，
  // 都在 startSoftDecode 内把关；video.error 的 code/message 已由
  // 诊断区“错误”行如实显示）。软解不接才走原有报错路径。
  if (v.error?.code === 4) {
    const verdict = verdictCache.value.get(source.Id) || probeDecodeSync(source)
    const at =
      currentTime.value > 0 ? currentTime.value : startedFromResume ? resumeSeconds.value : 0
    if (await startSoftDecode(source, verdict, at, { force: true })) return
  }
  failWithDiagnosis(source, '浏览器拒绝了这个视频流')
}

function toggleControlsVisibility(): void {
  if (locked.value) return
  if (phase.value !== 'playing') return
  controlsVisible.value = !controlsVisible.value
  if (controlsVisible.value) pokeControls()
}
function onVideoTap(): void {
  // 触屏点按已由手势状态机接管（延迟 260ms 判双击）：浏览器补发的 click 放行掉，
  // 免得同一次点按把控制层切两次；桌面鼠标没有手势介入，仍走这里的即时切换
  if (suppressGestureClick()) return
  toggleControlsVisibility()
}

/** 软解画布点按：与原生 video 点按同一口径（切换控制层显隐）；
    点按本身是用户手势，顺手补一次音频解锁（上下文被 iOS 拦住时
    只有手势内的 resume 能解开） */
function onSoftTap(): void {
  // 手势入口先同步把 iOS audioSession 置 playback（MSE 管线同样适用）：
  // 静音开关开着时也走媒体声道出声。
  ensurePlaybackAudioSession()
  const h = softHandle.value
  if (h) {
    void h
      .unlockAudio()
      .then((state) => {
        if (state === 'running') audioBlocked.value = false
      })
      .catch(() => {})
  }
  onVideoTap()
}

/** 播放器根节点任意点按都顺手补一次音频解锁（2026-12-11 真机
 * 复现）：用户拉进度条、点控制条都不会走到画布点按，唯独这些点
 * 按才是手势——在手势里 resume 才能解开 iOS 拦住的上下文。只在
 * 软解路径且上下文未 running 时试，1 秒节流；原生路径不走
 * AudioContext，不碰。 */
function onPlayerPointerDown(): void {
  // 任意点按都是用户手势：先同步把 audioSession 置 playback。
  ensurePlaybackAudioSession()
  if (!softActive.value) return
  if (softAudioContextState() === 'running') return
  const now = Date.now()
  if (now - lastRootUnlockAt < 1000) return
  lastRootUnlockAt = now
  const h = softHandle.value
  if (!h) return
  void h
    .unlockAudio()
    .then((state) => {
      if (state === 'running') audioBlocked.value = false
    })
    .catch(() => {})
}

/** 常驻“没声音”提示钮点按：手势内解锁，解开即撤钮。 */
function onAudioBlockedTap(): void {
  // 手势入口先同步把 audioSession 置 playback（MSE 管线同样适用）。
  ensurePlaybackAudioSession()
  const h = softHandle.value
  if (!h) return
  void h
    .unlockAudio()
    .then((state) => {
      if (state === 'running') audioBlocked.value = false
    })
    .catch(() => {})
}

/** 打开弹幕设置：弹幕层原生与软解路径都渲染（见模板 .wp-dm-layer 注释），
    软解同样放行，不再拦截。 */
function openDanmaku(): void {
  danmakuOpen.value = true
}
function openSubtitles(): void {
  // 字幕已接 AVPlayer 外挂字幕（起播传参见 startSoftPlayerInstance
  // 的 subtitles，运行中选轨/延时走 softHandle 同步），软解下照常开
  subtitleOpen.value = true
}
/** 开设置面板：可指定子页（控制栏「选集」直接进选集页，2026-12-14） */
function openSettings(view: 'main' | 'versions' | 'episodes' | 'speed'): void {
  settingsView.value = view
  settingsOpen.value = true
}

// ---------- 上报 ----------
// 进度上报（起播 / 15 秒心跳 / 停止）已拆到 composables/player/usePlaybackReport.ts（F2），
// 与本地断点续播同处一个 composable（resumeSeconds 等见「基础派生」处接入）。

// ---------- 控制 ----------

function pokeControls(): void {
  if (phase.value !== 'playing' || locked.value) return
  controlsVisible.value = true
  void nextTick(measureLayout)
  window.clearTimeout(controlsTimer)
  controlsTimer = window.setTimeout(() => {
    if (!isPaused.value) controlsVisible.value = false
  }, 3500)
}
function togglePlay(): void {
  if (wtGuestLocked.value) {
    showToast('只有房主能控制播放')
    pokeControls()
    return
  }
  const soft = softHandle.value
  if (soft) {
    if (isPaused.value) {
      // 按钮点按是用户手势：恢复播放顺手解锁音频上下文
      void soft
        .unlockAudio()
        .then((state) => {
          if (state === 'running') audioBlocked.value = false
        })
        .catch(() => {})
      void soft.play()
    } else void soft.pause()
    pokeControls()
    return
  }
  const v = videoEl.value
  if (!v) return
  if (v.paused) void v.play()
  else v.pause()
  pokeControls()
}
function onSeekInput(e: Event): void {
  if (wtGuestLocked.value) return
  // 拖动中进度不动是正常的：先清 remux 停滞看门狗，提交后由 seek 落定重新武装
  resetRemuxStallWatch()
  seeking.value = true
  const val = Number((e.target as HTMLInputElement).value)
  seekPreview.value = (val / 1000) * (duration.value || 0)
}
function onSeekCommit(e: Event): void {
  if (wtGuestLocked.value) return
  seekDragging.value = false
  const val = Number((e.target as HTMLInputElement).value)
  const target = (val / 1000) * (duration.value || 0)
  seekTo(target)
}
/** 统一 seek（App 质感线 3 手势线接入）：软解 / L1 remux / 原生三管线共用。
 *  poke=false 时由调用方（手势）自己维持控制层显隐，不顺手亮出控制条。 */
function seekTo(target: number, poke = true): void {
  if (wtGuestLocked.value) return
  const soft = softHandle.value
  if (soft) {
    void soft.seek(target).catch(() => {})
  } else {
    const remux = remuxHandle.value
    if (remux) {
      // L1 remux：缓冲内廉价原生跳，缓冲外才 abort 旧读取、重建目标附近的 MSE 封装；
      // 先清停滞看门狗，落定后再武装，避免把在飞的 seek 误判成 15s 停滞
      resetRemuxStallWatch()
      void remux
        .seek(target)
        .catch(() => {})
        .then(() => {
          if (remuxHandle.value) armRemuxStallWatch()
        })
    } else {
      const v = videoEl.value
      if (!v) return
      // 原生 seek 归看门狗驱动管（utils/nativeSeek）：冷段卡住时亮
      // 「正在定位」、自动重试一次、仍无结果判失败上错误页，不许再
      // 像旧行为那样把 currentTime 一设就不管、静默冻结。驱动缺席
      // （元素未就绪）时回落旧行为直接设值。
      const driver = ensureNativeDriver()
      if (driver) driver.seekTo(target)
      else {
        try {
          v.currentTime = target
        } catch {
          /* 不支持定位的流忽略 */
        }
      }
    }
  }
  seeking.value = false
  currentTime.value = target
  sendProgress(isPaused.value)
  if (poke) pokeControls()
  wtBroadcast('seek')
}
function toggleLock(): void {
  locked.value = !locked.value
  controlsVisible.value = !locked.value
  if (!locked.value) pokeControls()
}

// ---------- 静音 / 全屏 / 音量（四项细节 #4，桌面键鼠入口） ----------
// 音量/静音镜像与整页全屏/横屏逻辑已拆到 composables/player/usePlayerVolumeFullscreen.ts
// （F2）；fullscreenchange / orientationchange 监听仍在下方生命周期里绑定。
const {
  muted,
  volDragging,
  displayVolume,
  displayVolumePct,
  volBubbleLeft,
  immersive,
  fullscreenLabel,
  syncVolumeFromVideo,
  onVolGrab,
  onVolRelease,
  onVolumeInput,
  setVolume,
  onVolumeChange,
  toggleMute,
  nudgeVolume,
  toggleFullscreen,
  onFullscreenChange,
  onOrientationChange,
} = usePlayerVolumeFullscreen({
  videoEl,
  rootEl,
  softActive,
  showToast,
  pokeControls,
  measureLayout,
})

/** 键盘快进/快退（←/→ ±10s）：软解走软解时钟，原生走原生看门狗驱动 */
function seekBy(delta: number): void {
  if (wtGuestLocked.value) return
  const soft = softHandle.value
  const v = videoEl.value
  const now = soft ? currentTime.value : v?.currentTime || currentTime.value
  const max = duration.value > 0 ? duration.value : Number.POSITIVE_INFINITY
  const target = Math.min(max, Math.max(0, now + delta))
  seekTo(target)
}

// ---------- 手机端原生手势（App 质感线 3） ----------
// 状态机在 composables/player/usePlayerGestures.ts；这里只做依赖接线。
const isIOSDevice = detectDevice().platform === 'ios'
/** 手势临时倍速（长按 2×）：软解走 soft.setRate(rate*2)，非软解写 playbackRate
 *  （乘微调因子）；null 恢复基础倍速（原生回 applyEffectiveRate） */
function applyTempRate(multiplier: number | null): void {
  const soft = softHandle.value
  if (soft) {
    soft.setRate(rate.value * (multiplier ?? 1))
    return
  }
  if (multiplier === null) {
    applyEffectiveRate()
    return
  }
  const v = videoEl.value
  if (!v) return
  try {
    v.playbackRate = rate.value * multiplier * currentMicroFactor()
  } catch {
    /* 个别流不支持调速，忽略 */
  }
}
const {
  dimOpacity,
  hud: gestureHud,
  ripple: gestureRipple,
  onPointerDown: handleGestureDown,
  onPointerMove: handleGestureMove,
  onPointerUp: handleGestureUp,
  onPointerCancel: handleGestureCancel,
  suppressClick: suppressGestureClick,
  isInteractive: isGestureInteractiveTarget,
  dispose: disposePlayerGestures,
} = usePlayerGestures({
  isActive: () => phase.value === 'playing',
  isLocked: () => locked.value,
  isGuestLocked: () => wtGuestLocked.value,
  isPaused: () => isPaused.value,
  getViewport: () => ({
    width: rootEl.value?.clientWidth || window.innerWidth || 1,
    height: rootEl.value?.clientHeight || window.innerHeight || 1,
  }),
  getCurrentTime: () => currentTime.value,
  getDuration: () => duration.value,
  isSoft: () => softActive.value,
  isIOS: () => isIOSDevice,
  getRate: () => rate.value,
  applyTempRate,
  getVolume: () => {
    const v = videoEl.value
    return v && Number.isFinite(v.volume) ? v.volume : 1
  },
  setVolume,
  // 手势 seek 不顺手唤醒控制条（由单击 / 点击控制层自己管显隐）
  seekTo: (target) => seekTo(target, false),
  togglePlay,
  toggleControls: toggleControlsVisibility,
  showToast,
})
/** 根节点 pointerdown：先走原有音频解锁入口（契约：首行 ensurePlaybackAudioSession），
 *  再把同一事件交给手势状态机 */
function onRootPointerDown(e: PointerEvent): void {
  onPlayerPointerDown()
  handleGestureDown(e)
}
/** 触屏 touchstart：只有落在交互控件（控制层等）上才顺手续亮控制条；
 *  画面区点按由手势状态机接管（单击延迟 260ms 判双击），不在按下瞬间亮条 */
function onRootTouchStart(e: TouchEvent): void {
  if (isGestureInteractiveTarget(e.target)) pokeControls()
}
/** 桌面鼠标悬停续亮控制条：触屏点按 / 滑动后浏览器会补发兼容 mousemove
 *  （Chrome 标 sourceCapabilities.firesTouchEvents），不拿它当桌面悬停——
 *  触屏的控制层显隐由手势单击（延迟 260ms）自己管，否则一次点按会先亮再切 */
function onRootMouseMove(e: MouseEvent): void {
  if (suppressGestureClick()) return
  const caps = (e as MouseEvent & { sourceCapabilities?: { firesTouchEvents?: boolean } })
    .sourceCapabilities
  if (caps?.firesTouchEvents) return
  pokeControls()
}
/** 关掉最上面的弹层（Esc）：有弹层就关，返回 true */
function closeTopSheet(): boolean {
  if (danmakuOpen.value) {
    danmakuOpen.value = false
    return true
  }
  if (subtitleOpen.value) {
    subtitleOpen.value = false
    return true
  }
  if (settingsOpen.value) {
    settingsOpen.value = false
    return true
  }
  if (togetherOpen.value) {
    togetherOpen.value = false
    return true
  }
  return false
}
function isTypingTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null
  if (!el) return false
  const tag = el.tagName
  return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || el.isContentEditable === true
}
function onDanmakuSettings(s: DanmakuSettings): void {
  danmaku.value = s
  persistDanmaku()
  // 重新打开弹幕：立即确保当前窗已拉，不等下一个 tick
  if (s.enabled) ensureDanmakuAround(currentTime.value)
}

// ---------- 站内弹幕（拉取 / 冒出 / 发送） ----------

/* 弹幕排版（2026-12-14 弹幕防糊脸）：字号/行高/轨道数由
   utils/danmakuLayout.ts 的纯函数算（矮画面 13–15px、半屏只占上方
   42%、行高 1.55 倍、同轨按文本宽度算最小头距，不再叠字）；全屏档
   仍给底部字幕带留 24% 不放弹幕。 */
const DM_DURATION_S = { slow: 13, standard: 10, fast: 7.5 } as const
const DM_CAP = { low: 4, standard: 8, high: 14 } as const
/** 顶栏下沿预留（弹幕不从返回胶囊/标题/一起看钮上飘过）：
 * 画面顶到视口顶（横屏、桌面满幅）时留 48–64px 顶栏带；
 * 竖屏手机画面居中、上方本来就是黑边，只留 10px */
function dmTopInset(stageH: number): number {
  if (stageTop.value >= 80) return 10
  return Math.min(64, Math.max(46, stageH * 0.14))
}
/** 当前设置下的弹幕排版：字号、行高、可轨道数、区域像素高 */
function dmLayout(): DanmakuMetrics {
  const stageH = stageBox.value.h || window.innerHeight * 0.5
  return danmakuMetrics(stageH, danmaku.value.area, danmaku.value.fontSize, dmTopInset(stageH))
}
/** 每条轨道「下一条最早可进入」的时刻（秒，performance 时钟）与
 * 轮转起点：同轨防重叠用，跳转/换集/设置变更时清空重排 */
let dmLaneBusyUntil: number[] = []
let dmLaneCursor = 0
function resetDanmakuLanes(): void {
  dmLaneBusyUntil = []
  dmLaneCursor = 0
}
function resetDanmakuData(): void {
  danmakuGeneration++
  danmakuGuid = ''
  danmakuSiteOn.value = false
  danmakuPool.value = []
  flying.value = []
  danmakuWindowsDone = new Set()
  danmakuWindowsFetching = new Set()
  danmakuPendingAttempts = new Map()
  danmakuSpawnIdx = 0
  danmakuLastTick = 0
  resetDanmakuLanes()
  for (const t of danmakuTimers) window.clearTimeout(t)
  danmakuTimers.clear()
}

async function initDanmaku(guid: string): Promise<void> {
  resetDanmakuData()
  danmakuGuid = guid
  const gen = danmakuGeneration
  // 首窗先探站点开关：404 = 开关关，整组弹幕 UI 不出现。
  // pending（外部源后台填充中）由 ensureDanmakuWindow 定时重试
  // 同一窗，不再等播放到 120 秒拉下一窗（首窗弹幕不丢）。
  await ensureDanmakuWindow(0, gen, true)
}

/** 确保某窗已拉到最终结果：done/在拉则跳过；pending 定时重试
 *  同一窗（上限见 danmakuWindow）；失败静默，tick 下一轮再试。
 *  probe=true 时 404 判定站点开关关（仅首窗探活走这条）。 */
async function ensureDanmakuWindow(
  from: number,
  gen: number,
  probe = false,
): Promise<void> {
  if (gen !== danmakuGeneration || !danmakuGuid) return
  if (danmakuWindowsDone.has(from) || danmakuWindowsFetching.has(from)) return
  danmakuWindowsFetching.add(from)
  try {
    const win = await fetchDanmakuWindow(
      danmakuGuid,
      from,
      from + DANMAKU_CHUNK_SECONDS,
    )
    if (gen !== danmakuGeneration) return
    danmakuSiteOn.value = true
    mergeDanmakuItems(win.items)
    if (win.external_pending) {
      const attempt = (danmakuPendingAttempts.get(from) ?? 0) + 1
      danmakuPendingAttempts.set(from, attempt)
      if (danmakuPendingShouldRetry(attempt)) {
        const timer = window.setTimeout(() => {
          danmakuTimers.delete(timer)
          void ensureDanmakuWindow(from, gen)
        }, DANMAKU_PENDING_RETRY_MS)
        danmakuTimers.add(timer)
      } else {
        // 重试到上限仍 pending：放弃本窗（站内弹幕已合并），
        // 记 done 防 tick 反复打接口
        danmakuWindowsDone.add(from)
      }
    } else {
      danmakuWindowsDone.add(from)
      danmakuPendingAttempts.delete(from)
    }
  } catch (e) {
    if (gen !== danmakuGeneration) return
    const status = (e as { response?: { status?: number } })?.response?.status
    if (probe && status === 404) {
      // 404 = 站点开关关：整组弹幕 UI 不出现，不打扰播放
      danmakuSiteOn.value = false
    } else if (probe) {
      // 首窗探活遇网络抖动不许永久关弹幕：同 pending 口径重试
      const attempt = (danmakuPendingAttempts.get(from) ?? 0) + 1
      danmakuPendingAttempts.set(from, attempt)
      if (danmakuPendingShouldRetry(attempt)) {
        const timer = window.setTimeout(() => {
          danmakuTimers.delete(timer)
          void ensureDanmakuWindow(from, gen, true)
        }, DANMAKU_PENDING_RETRY_MS)
        danmakuTimers.add(timer)
      }
    }
    /* 非首窗拉取失败静默：播放头继续走，tick 下一轮再试 */
  } finally {
    if (gen === danmakuGeneration) danmakuWindowsFetching.delete(from)
  }
}

/** 按播放头确保所在窗+下一窗已拉（seek 到未拉区域直达目标窗） */
function ensureDanmakuAround(t: number): void {
  if (!danmakuSiteOn.value) return
  const gen = danmakuGeneration
  for (const from of danmakuWindowsNeeded(t, duration.value)) {
    void ensureDanmakuWindow(from, gen)
  }
}

function mergeDanmakuItems(items: DanmakuItem[]): void {
  if (!items.length) return
  const seen = new Set(danmakuPool.value.map((i) => i.id))
  const fresh = items.filter((i) => !seen.has(i.id))
  if (!fresh.length) return
  danmakuPool.value = [...danmakuPool.value, ...fresh].sort(
    (a, b) => a.position_seconds - b.position_seconds || a.id - b.id,
  )
  // 补拉早期窗会把新条目插到冒出下标之前：按 lastTick 重定位，
  // 已过点的不重播、刚补到的下一 tick 正常冒出
  danmakuSpawnIdx = danmakuSpawnIndexAfter(
    danmakuPool.value,
    danmakuLastTick,
    danmaku.value.offsetSeconds,
  )
}

function spawnDanmaku(entry: DanmakuItem): void {
  const layout = dmLayout()
  // 同屏上限：密度档值与轨道容量取小（轨道少时再密也糊）
  const cap = Math.min(DM_CAP[danmaku.value.density], layout.lanes * 2)
  if (flying.value.length >= cap) return
  // 同轨防重叠：按文本宽度 + 安全间距算出本轨道的最短头距，轨道还
  // 没空出来就换下一条；全忙则丢这条（宁少不糊）
  const width = stageBox.value.w || window.innerWidth
  const now = performance.now() / 1000
  if (dmLaneBusyUntil.length !== layout.lanes) {
    dmLaneBusyUntil = Array.from({ length: layout.lanes }, () => 0)
    dmLaneCursor %= layout.lanes
  }
  const order = Array.from({ length: layout.lanes }, (_, i) => (dmLaneCursor + i) % layout.lanes)
  const lane = pickLane(dmLaneBusyUntil, now, order)
  if (lane < 0) return
  dmLaneCursor = (lane + 1) % layout.lanes
  const key = danmakuKeySeq++
  const dur = DM_DURATION_S[danmaku.value.speed]
  const textW = estimateTextWidthPx(entry.text, layout.fontPx)
  dmLaneBusyUntil[lane] = now + laneHeadwaySeconds(textW, width, dur, layout.fontPx * 1.6)
  flying.value = [
    ...flying.value,
    {
      key,
      text: entry.text,
      lane,
      topPx: layout.top + lane * layout.laneH,
      duration: dur,
      sizePx: layout.fontPx,
    },
  ]
  const timer = window.setTimeout(() => {
    danmakuTimers.delete(timer)
    flying.value = flying.value.filter((f) => f.key !== key)
  }, dur * 1000 + 300)
  danmakuTimers.add(timer)
}

function danmakuTick(t: number): void {
  // 所在窗+下一窗按需拉取（seek 直达、pending 重试由定时器管）；
  // 暂停/弹幕关时也预拉，打开/恢复播放即有弹幕
  ensureDanmakuAround(t)
  if (
    !danmakuSiteOn.value ||
    !danmaku.value.enabled ||
    phase.value !== 'playing'
  ) {
    danmakuLastTick = t
    return
  }
  const offset = danmaku.value.offsetSeconds
  // 跳转（seek / 换集）：重定位冒出下标、清掉在飞的，避免旧点弹幕串场
  if (Math.abs(t - danmakuLastTick) > 2) {
    flying.value = []
    resetDanmakuLanes()
    danmakuSpawnIdx = danmakuSpawnIndexAfter(danmakuPool.value, t, offset)
  }
  while (danmakuSpawnIdx < danmakuPool.value.length) {
    const entry = danmakuPool.value[danmakuSpawnIdx]
    if (entry.position_seconds + offset > t) break
    if (entry.position_seconds + offset > danmakuLastTick) {
      spawnDanmaku(entry)
    }
    danmakuSpawnIdx++
  }
  danmakuLastTick = t
}

watch(currentTime, (t) => danmakuTick(t))
watch(diagVisible, (visible) => {
  if (visible) startDiagTimer()
  else stopDiagTimer()
})
/** 当前完整设置对象（同步口径：danmaku / rate / subtitle / autoPlayNext 四个顶层键） */
function currentPlayerPrefs(): PlayerPrefs {
  return {
    danmaku: danmaku.value,
    rate: rate.value,
    subtitle: { fontSize: subtitleFontSize.value, delayMs: subtitleDelayMs.value },
    autoPlayNext: autoPlayNext.value,
    microRateMatch: microRateMatch.value,
  }
}
/** 任一设置变更后调：本地整存 + 防抖回推服务端（失败静默、本地为准）。 */
function persistPlayerPrefs(): void {
  const prefs = currentPlayerPrefs()
  saveLocalPlayerPrefs(prefs)
  schedulePushPlayerPrefs(prefs)
}
function persistDanmaku(): void {
  persistPlayerPrefs()
}
/**
 * 挂载后异步同步：拉服务端设置、本地优先合并，只应用「本地原本没有、
 * 服务端补来的」顶层键——不覆盖用户在本机已有的选择。全程不阻塞起播，
 * 失败静默（sync 内部已吞）。
 */
async function applyRemotePlayerPrefs(): Promise<void> {
  const local = loadLocalPlayerPrefs()
  const merged = await syncPlayerPrefsFromServer()
  if (local.danmaku === undefined && merged.danmaku) {
    danmaku.value = withDanmakuDefaults(merged.danmaku)
  }
  if (local.rate === undefined && typeof merged.rate === 'number' && merged.rate > 0) {
    rate.value = merged.rate
    const soft = softHandle.value
    if (soft) soft.setRate(merged.rate)
    else applyEffectiveRate()
  }
  if (local.subtitle === undefined && merged.subtitle) {
    subtitleFontSize.value = merged.subtitle.fontSize
    if (merged.subtitle.delayMs !== subtitleDelayMs.value) {
      subtitleDelayMs.value = merged.subtitle.delayMs
      void loadSubtitleCues()
    }
  }
  if (local.autoPlayNext === undefined && merged.autoPlayNext !== undefined) {
    autoPlayNext.value = merged.autoPlayNext !== false
  }
  if (local.microRateMatch === undefined && merged.microRateMatch !== undefined) {
    microRateMatch.value = merged.microRateMatch === true
    applyEffectiveRate()
  }
}
function onTogether(): void {
  togetherOpen.value = true
}
function goBack(): void {
  sendStopped()
  if (window.history.length > 1) router.back()
  else void router.push({ name: 'media-detail', params: { id: itemId.value } })
}

// ---------- 字幕（原生路自绘叠层 / 软解路 AVPlayer） ----------
// 字幕状态（主/副轨、延迟、字号）、VTT cue 装载与原生路两层叠层已拆到
// composables/player/usePlayerSubtitles.ts（F2）；这里只注入播放器上下文
// 并把同名 ref / 动作接回模板与偏好同步（模板绑定零改动）。
const {
  primarySub,
  secondarySub,
  subtitleDelayMs,
  subtitleFontSize,
  sub1Text,
  sub2Text,
  subsStyle,
  loadSubtitleCues,
  onPrimarySub,
  onSecondarySub,
  onSubtitleDelay,
  nudgeSubtitleDelay,
  onSubtitleFontSize,
} = usePlayerSubtitles({
  currentSource,
  softHandle,
  softActive,
  phase,
  currentTime,
  controlsVisible,
  locked,
  stageHeight,
  stageBottomRel,
  barTopRel,
  barHeight,
  isGraphicSubtitleIndex,
  initialDelayMs: bootPrefs.subtitle?.delayMs ?? 0,
  initialFontSize: bootPrefs.subtitle?.fontSize,
  showToast,
  persistPlayerPrefs,
})

// ---------- 设置面板动作 ----------

/** 播放信息叠显开关（差距 #17）：只管本页叠显层显隐，不进偏好持久化 */
function onInfoVisible(v: boolean): void {
  infoVisible.value = v
}
/** 自动连播开关（差距 #20）：随播放器偏好持久化 */
function onAutoPlayNext(v: boolean): void {
  autoPlayNext.value = v
  persistPlayerPrefs()
}
function onRate(r: number): void {
  rate.value = r
  persistPlayerPrefs()
  const soft = softHandle.value
  if (soft) {
    soft.setRate(r)
    return
  }
  applyEffectiveRate()
}
/** 帧率微调匹配开关：随偏好持久化，开/关即时重估生效速率 */
function onMicroRateMatch(v: boolean): void {
  microRateMatch.value = v
  persistPlayerPrefs()
  applyEffectiveRate()
}

async function onSelectSource(sourceId: string): Promise<void> {
  const info = playbackInfo.value
  if (!info) return
  const source = info.MediaSources.find((s) => s.Id === sourceId)
  if (!source || source.Id === currentSource.value?.Id) {
    settingsOpen.value = false
    return
  }
  settingsOpen.value = false
  let cached = verdictCache.value.get(source.Id)
  if (!cached) {
    cached = await probeDecode(source)
    verdictCache.value.set(source.Id, cached)
  }
  const at = currentTime.value
  const wasPlaying = phase.value === 'playing' && !isPaused.value
  currentSource.value = source
  clearReportedPlaying()
  // 切版本后字幕轨索引随新源走：保留同 Index 选择，新源没有就清掉
  const valid = new Set(
    streamsOf(source)
      .filter((s) => s.Type === 'Subtitle')
      .map((s) => s.Index),
  )
  if (primarySub.value !== null && !valid.has(primarySub.value)) primarySub.value = null
  if (secondarySub.value !== null && !valid.has(secondarySub.value)) secondarySub.value = null
  phase.value = 'preparing'
  prepStepIndex.value = 1
  // 解不了的新版本同样先过软解决策（软解/提示卡/原生试播三选一）
  await playSource(source, at)
  if (wasPlaying && !softActive.value) videoEl.value?.play().catch(() => {})
}

function onSelectEpisode(id: string): void {
  settingsOpen.value = false
  goEpisode(episodes.value.find((ep) => ep.Id === id))
}
function goEpisode(ep: EmbyItem | undefined): void {
  if (!ep) return
  sendStopped()
  // 选线是会话级选择、切集保留；字幕 Index 是每集自己的轨，切集丢弃回默认
  void router.push({
    name: 'web-player',
    params: { id: ep.Id },
    query: lineBase.value ? { line: lineBase.value } : {},
  })
}

function onScreenshot(): void {
  if (softActive.value) {
    showToast('软解模式暂不支持截图')
    return
  }
  const v = videoEl.value
  if (!v || !v.videoWidth) {
    showToast('现在还没有画面可截')
    return
  }
  try {
    const canvas = document.createElement('canvas')
    canvas.width = v.videoWidth
    canvas.height = v.videoHeight
    const ctx = canvas.getContext('2d')
    if (!ctx) return
    ctx.drawImage(v, 0, 0)
    canvas.toBlob((blob) => {
      if (!blob) {
        showToast('截图失败')
        return
      }
      const a = document.createElement('a')
      a.href = URL.createObjectURL(blob)
      a.download = `${item.value?.Name || 'aetrix'}-${Math.floor(v.currentTime)}s.png`
      a.click()
      window.setTimeout(() => URL.revokeObjectURL(a.href), 4000)
      showToast('截图已保存')
    }, 'image/png')
  } catch {
    showToast('这条线路不允许截图（跨域限制）')
  }
  settingsOpen.value = false
}

// 小窗（画中画）：只用标准 requestPictureInPicture；浏览器不支持时
// 设置弹层根本不渲染这一行（pipSupported 为假），不留假钮。
// Safari 的 webkitSetPresentationMode 非标准口径，不在本单范围内。
const pipSupported =
  typeof document !== 'undefined' &&
  'pictureInPictureEnabled' in document &&
  document.pictureInPictureEnabled &&
  typeof HTMLVideoElement !== 'undefined' &&
  'requestPictureInPicture' in HTMLVideoElement.prototype

async function onPip(): Promise<void> {
  if (softActive.value) {
    showToast('软解模式暂不支持小窗')
    return
  }
  const v = videoEl.value
  if (!v || !pipSupported) return
  try {
    if (document.pictureInPictureElement) {
      await document.exitPictureInPicture()
    } else {
      await v.requestPictureInPicture()
    }
    settingsOpen.value = false
  } catch {
    showToast('小窗没打开，可能被浏览器拦了')
  }
}

// ---------- 生命周期 ----------

function onKeydown(e: KeyboardEvent): void {
  // 输入框里的按键归输入框（弹幕/搜索框等），不抢
  if (isTypingTarget(e.target)) return
  // 字幕延迟微调：Ctrl − / Ctrl +（含 ⌘；0.1 秒步进，与面板 stepper 同源）
  if ((e.ctrlKey || e.metaKey) && !e.altKey) {
    if (e.key === '-' || e.key === '_') {
      e.preventDefault()
      nudgeSubtitleDelay(-100)
      return
    }
    if (e.key === '+' || e.key === '=') {
      e.preventDefault()
      nudgeSubtitleDelay(100)
      return
    }
  }
  if (e.key === 'Escape' && !e.altKey && !e.ctrlKey && !e.metaKey) {
    if (closeTopSheet()) {
      e.preventDefault()
      return
    }
  }
  if (e.altKey || e.ctrlKey || e.metaKey) return
  if (phase.value !== 'playing') return
  const v = videoEl.value
  if (!v && !softHandle.value) return
  switch (e.key) {
    case ' ':
      e.preventDefault()
      togglePlay()
      break
    case 'k':
    case 'K':
      e.preventDefault()
      togglePlay()
      break
    case 'm':
    case 'M':
      e.preventDefault()
      toggleMute()
      break
    case 'f':
    case 'F':
      e.preventDefault()
      void toggleFullscreen()
      break
    case 'c':
    case 'C':
      e.preventDefault()
      if (subtitleOpen.value) subtitleOpen.value = false
      else openSubtitles()
      break
    case 'd':
    case 'D':
      if (!danmakuSiteOn.value) return
      e.preventDefault()
      if (danmakuOpen.value) danmakuOpen.value = false
      else openDanmaku()
      break
    case 'ArrowRight':
      e.preventDefault()
      if (e.shiftKey) {
        if (nextEpisode.value) goEpisode(nextEpisode.value)
      } else seekBy(10)
      break
    case 'ArrowLeft':
      e.preventDefault()
      if (e.shiftKey) {
        if (prevEpisode.value) goEpisode(prevEpisode.value)
      } else seekBy(-10)
      break
    case 'ArrowUp':
      e.preventDefault()
      nudgeVolume(0.05)
      break
    case 'ArrowDown':
      e.preventDefault()
      nudgeVolume(-0.05)
      break
    default:
      break
  }
}
function onVisibility(): void {
  if (document.hidden) {
    sendProgress(isPaused.value)
    // 切后台/锁屏：先把断点补记一次（jetsam 后未必有 pagehide）。
    saveResumeProgress(true)
  }
}

/** 页面卸载/刷新：断点补记一次（正常刷新与回详情都靠它；jetsam
 * 杀进程时未必跑，节流写是底线）。 */
function onPageHide(): void {
  saveResumeProgress(true)
}

watch(
  () => route.params.id,
  (id) => {
    if (id) {
      if (wtInRoom.value) {
        wt.leave()
        showToast('已切换条目，退出了一起看')
      }
      clearReportedPlaying()
      stopProgressTimer()
      // 切集：软解 / L1 remux 实例先停掉（新集按自己的版本重新决策）
      void destroySoft()
      void destroyRemux()
      // 切集：断流自动重连额度与看门狗都重新算
      stallAttempts = 0
      resetStallWatch()
      // 切集：断点是每集自己的，新集重新读记录（旧集的点不许串入）
      applyLocalResume()
      // 切集：字幕选择是每集自己的，复位后按新集的 query/默认轨重新定
      primarySub.value = null
      secondarySub.value = null
      videoAspect.value = null
      void loadItem(String(id)).then(() => applyRouteSub())
    }
  },
)

onMounted(() => {
  document.body.style.overflow = 'hidden'
  document.addEventListener('keydown', onKeydown)
  document.addEventListener('visibilitychange', onVisibility)
  document.addEventListener('fullscreenchange', onFullscreenChange)
  window.addEventListener('orientationchange', onOrientationChange)
  if (stageEl.value && typeof ResizeObserver !== 'undefined') {
    stageObserver = new ResizeObserver(() => measureLayout())
    stageObserver.observe(stageEl.value)
    if (rootEl.value) stageObserver.observe(rootEl.value)
    measureLayout()
  }
  window.addEventListener('resize', measureLayout)
  window.addEventListener('pagehide', onPageHide)
  // 断点续播：挂载时读本地记录（同条目、同版本、24 小时内才认），
  // 续播点与服务端进度取更新者（见 resumeSeconds）。
  applyLocalResume()
  // 软解类预加载（2026-12-11 真机复现）：AVPlayer 动态 import 要
  // 走网络，挂载时先加载好，start() 手势里的音频预热才能同步建
  // 上下文；失败静默（起播时 createSoftPlayer 再正常加载一次）。
  void preloadSoftPlayerClass()
  // 显示刷新率一次性采样（非常驻 rAF）：iOS Safari 钳 60，测值标下限
  void measureDisplayRefreshRate().then((hz) => {
    if (!hz) return
    displayHz.value = hz
    displayHzLowerBound.value =
      hz <= 60 && /iPhone|iPad|iPod/.test(navigator.userAgent)
    applyEffectiveRate()
  })
  // 播放器设置后端同步（⚠️11）：异步拉服务端设置补本地缺的键，不阻塞起播
  void applyRemotePlayerPrefs()
  // 字幕预选：弹层带了 sub 就按它，没带跟服务端 DefaultSubtitleStreamIndex（在 applyRouteSub 内兜底）
  void loadItem(itemId.value).then(() => {
    applyRouteSub()
    // 邀请链接带 ?wt=房间码 打开时自动入房（服务端逐人过播放门禁）
    if (wtJoinCode.value) wt.joinRoom(wtJoinCode.value)
  })
  // 房主锚点：每 10 秒把当前进度/播放态对齐给全房，成员据此纠偏
  wtStateTimer = window.setInterval(() => {
    const v = videoEl.value
    if (wtInRoom.value && wtIsHost.value && phase.value === 'playing' && v) {
      wt.sendState(v.currentTime || 0, !v.paused, v.playbackRate || 1)
    }
  }, 10000)
  // 成员自查：按同步参数「自动对齐间隔」拿最新锚点外推自查（G-198）
  wtRestartAlignTimer()
})
onUnmounted(() => {
  stopWait(true)
  disposePlayerGestures()
  document.body.style.overflow = ''
  document.removeEventListener('keydown', onKeydown)
  document.removeEventListener('visibilitychange', onVisibility)
  document.removeEventListener('fullscreenchange', onFullscreenChange)
  window.removeEventListener('orientationchange', onOrientationChange)
  window.removeEventListener('resize', measureLayout)
  window.removeEventListener('pagehide', onPageHide)
  stageObserver?.disconnect()
  stageObserver = null
  clearPendingMetaSeek()
  window.clearTimeout(controlsTimer)
  window.clearTimeout(toastTimer)
  window.clearTimeout(probeTimer)
  window.clearTimeout(probeTimer2)
  window.clearInterval(prepByteTimer)
  resetStallWatch()
  resetRemuxStallWatch()
  stopDiagTimer()
  stopNoAudioWatch()
  stopFrameSync()
  stopProgressTimer()
  window.clearInterval(wtStateTimer)
  window.clearInterval(wtAlignTimer)
  resetDanmakuData()
  wt.dispose()
  nativeDriver?.dispose()
  nativeDriver = null
  void destroySoft()
  void destroyRemux()
  sendStopped()
})
</script>

<style scoped>
.wp-root {
  position: fixed;
  inset: 0;
  z-index: 300;
  background: #000;
  color: #fff;
  overflow: hidden;
  overscroll-behavior: none;
  /* 手机端手势区（App 质感线 3）：禁止滚动/回弹/长按选字与系统菜单，
     触控全部由 pointer 手势状态机接管；不做任何 CSS 伪横屏旋转 */
  touch-action: none;
  user-select: none;
  -webkit-user-select: none;
  -webkit-touch-callout: none;
  font-family: inherit;
}
/* 中和全局 mobile.css 的老触控规则（≤768px 时 button/a 一律
   min-height:44px）：播放器面按友站数值走（返回胶囊 35、锁钮 Ø43、
   控制条图标 38、开始钮 46/42），不许被全局规则撑高。
   同 StreamShell（片库面）与 PlayerSchemeSheet（.psp）口径。
   播放器不在 StreamShell 内、选版本弹层 Teleport 到 body，
   两处都拿不到 .stream-scope 的中和，必须在各自作用域里补。
   注意：必须用 :deep()——scoped 编译会把 `.wp-root button` 编成
   `button[data-v-本组件]`，只命中本模板的钮；弹层（子组件模板）的钮
   带子组件自己的 hash，中和不到（Check 第二轮实证：一起看创建钮
   仍被顶成 44px）；:deep() 之后才真正覆盖全部后代钮。 */
.wp-root :deep(button),
.wp-root :deep(a) {
  min-height: 0;
}
.wp-idle-cursor {
  cursor: none;
}
/* 窄高横屏（手机横拿，844×390 这类）：弹层开着时把控制条收起。
   控制条在横屏占 100px 高（屏幕的 1/4），不收起的话弹层只剩
   210px 的窄条、文字要一屏一屏地滚；收起后弹层有 324px，四弹层
   都能完整展开。面板一关控制条自动回来（v-show 只受
   controlsVisible/locked 控制，这里只是窄高屏的临时回避）。 */
@media (max-height: 500px) {
  .wp-root.wp-sheet-open .wp-bar {
    display: none;
  }
}
.wp-stage {
  position: absolute;
  inset: 0;
  margin: auto;
  /* 字幕字号以舞台高度为基准（cqh）：竖屏手机 16:9 画面只有约 219px
     高，按 vh 算字号会把字幕撑满画面；横屏/桌面又需要大字 */
  container-type: size;
  /* 无宽高比（元数据未到）时撑满视口，与旧行为一致；
     有宽高比时内联 style 按 contain 收缩（见 stageStyle） */
  width: 100%;
  height: 100%;
}
.wp-video {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  object-fit: contain;
  background: #000;
}
/* 软解画布（AVPlayer 自建 canvas）：与原生 video 同框同层，canvas
   撑满容器、按 contain 等比，不拉伸变形 */
.wp-soft {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  background: #000;
  /* 字幕字号 cqh 的计量容器（见下方 .ASS-dialogue 规则） */
  container-type: size;
}
.wp-soft canvas {
  width: 100% !important;
  height: 100% !important;
  object-fit: contain;
}
/* 手势模拟亮度蒙层（App 质感线 3）：纯黑叠层的 opacity 0–0.7 跟手变化，
   在弹幕之上、字幕（z-index 9）之下 —— 压暗画面与弹幕，字幕不跟着暗 */
.wp-dim {
  position: absolute;
  inset: 0;
  z-index: 8;
  background: #000;
  pointer-events: none;
  transition: opacity 0.08s linear;
}
/* 原生路字幕叠层（2026-12-14，2026-12-30 真机缩小）：主/副两条文本各占一层，
   字号四档（默认/小 0.75× / 中 1× / 大 1.35×）；叠层在 .wp-stage 内，竖直位置
   按播放状态换：控制条藏起时贴画面底（8%/16%），控制条出现时上台
   （17%/25%）不压进度条与按钮。
   2026-12-30 iPhone 竖屏真机反馈「字幕太大了，影响观感」：旧写法只有基础档
   有 cqh 覆盖，四档的 small/medium/large 覆写仍只按 vh 算（3.3vh 在 844 高
   手机上 ≈ 28px，small 档 2.5vh ≈ 21px），一选档就把 cqh 打回去；且厚重灰黑
   矩形底框挡住画面。现统一改为：
   - 字号优先按舞台高度 cqh（竖屏 16:9 画面高 ≈219px → 默认 13px，横屏 390px
     → 20px，桌面 810px → 封顶 32px）；无容器查询时回落 min(vh, vw) 双维限制
     （竖屏 390px 宽 → 14px，不会被 vh 撑大）；
   - 去掉矩形底框，改纯文字阴影描边；行高收紧到 1.25。 */
.wp-subs {
  position: absolute;
  left: 50%;
  bottom: 6%;
  transform: translateX(-50%);
  z-index: 9;
  width: max-content;
  max-width: min(92%, 960px);
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 4px;
  pointer-events: none;
}
/* 控制条出现时的上抬距离由 subsStyle 按实测条高算（见 subsStyle） */
.wp-sub1,
.wp-sub2 {
  max-width: 100%;
  padding: 0 2px;
  background: transparent;
  color: #fff;
  font-size: clamp(12px, min(4.5vh, 3.6vw), 32px);
  /* 支持容器查询的浏览器按舞台高度算（竖屏手机 ≈13px、横屏 ≈20px、桌面 ≈32px） */
  font-size: clamp(13px, 5.2cqh, 32px);
  line-height: 1.25;
  text-align: center;
  white-space: pre-wrap;
  text-shadow:
    0 1px 2px rgba(0, 0, 0, 0.95),
    0 0 4px rgba(0, 0, 0, 0.85),
    0 0 1px rgba(0, 0, 0, 0.9);
}
/* 副字幕略小一档（在 DOM 里排主字幕之上，两轨同显不重叠） */
.wp-sub2 {
  font-size: clamp(11px, min(4vh, 3.1vw), 28px);
  font-size: clamp(12px, 4.6cqh, 28px);
}
.wp-cue-small .wp-sub1 {
  font-size: clamp(10px, min(3.4vh, 2.7vw), 24px);
  font-size: clamp(11px, 3.9cqh, 24px);
}
.wp-cue-small .wp-sub2 {
  font-size: clamp(10px, min(3.1vh, 2.5vw), 21px);
  font-size: clamp(10px, 3.4cqh, 21px);
}
.wp-cue-medium .wp-sub1 {
  font-size: clamp(12px, min(4.5vh, 3.6vw), 32px);
  font-size: clamp(13px, 5.2cqh, 32px);
}
.wp-cue-medium .wp-sub2 {
  font-size: clamp(11px, min(4vh, 3.1vw), 28px);
  font-size: clamp(12px, 4.6cqh, 28px);
}
.wp-cue-large .wp-sub1 {
  font-size: clamp(16px, min(6vh, 4.9vw), 43px);
  font-size: clamp(17px, 7cqh, 43px);
}
.wp-cue-large .wp-sub2 {
  font-size: clamp(15px, min(5.3vh, 4.3vw), 38px);
  font-size: clamp(16px, 6.2cqh, 38px);
}
/* 软解字幕走 AVPlayer 的 ASS 渲染层（.ASS-dialogue），叠层规则对它
   无效：字号按同一组系数（0.72/1/1.35）映射为容器高度比例的扁平
   覆盖（default 不覆盖、用渲染层自带大小） */
.wp-cue-small .wp-soft .ASS-dialogue {
  font-size: 3.6cqh !important;
}
.wp-cue-medium .wp-soft .ASS-dialogue {
  font-size: 5cqh !important;
}
.wp-cue-large .wp-soft .ASS-dialogue {
  font-size: 6.75cqh !important;
}

.wp-top {
  position: absolute;
  top: 0;
  left: 0;
  right: 0;
  z-index: 20;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  /* 安全区四边都真实生效（2026-12-14 真机录屏：竖屏只有上边被避让，
     手机横拿（物理 844×390）时灵动岛/刘海跑到了左边，退出胶囊与
     一起看钮照样贴着物理边线被切）。左右用 max(14px, inset) 兼容
     不报安全区的浏览器。 */
  padding: calc(10px + env(safe-area-inset-top)) max(14px, env(safe-area-inset-right)) 10px
    max(14px, env(safe-area-inset-left));
  /* 友站顶栏无渐隐罩（f_10s/f_20s：胶囊直接压在画面上），去渐变 */
  background: transparent;
}
.wp-top-left {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}
/* 返回胶囊（2026-12-14 对齐友站顶栏）：左上恒为液态玻璃胶囊
   「‹ 返回」（未开始/准备态）/「‹ 退出播放」（播放中）＋右侧标题，
   干净不杂乱；不再随标题在位缩成无字圆钮。 */
.wp-back {
  flex: none;
  display: inline-flex;
  align-items: center;
  gap: 3px;
  height: 35px;
  padding: 0 14px 0 8px;
  border-radius: 18px;
  border: 1px solid var(--ax-glass-border);
  background: var(--ax-glass-d);
  backdrop-filter: var(--ax-glass-pill-filter);
  -webkit-backdrop-filter: var(--ax-glass-pill-filter);
  box-shadow: var(--ax-glass-pill-shadow);
  color: #fff;
  font-size: 14px;
  cursor: pointer;
  white-space: nowrap;
}
.wp-back-icon {
  flex: none;
}
.wp-back-text {
  white-space: nowrap;
}
/* 顶栏标题（友站实拍 d-01/d-03/m-01/m-03）：14px 白字，单行截断 */
.wp-top-title {
  flex: 1;
  min-width: 0;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  color: #fff;
  font-size: 14px;
}
.wp-together {
  flex: none;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  /* 友站一起看胶囊约 79×35（研究 §2.2） */
  height: 35px;
  padding: 0 16px;
  border-radius: 18px;
  border: 1px solid var(--ax-glass-border);
  background: var(--ax-glass-d);
  backdrop-filter: var(--ax-glass-pill-filter);
  -webkit-backdrop-filter: var(--ax-glass-pill-filter);
  box-shadow: var(--ax-glass-pill-shadow);
  color: #fff;
  font-size: 14px;
  cursor: pointer;
}
.wp-together.on {
  border-color: rgba(125, 211, 252, 0.55);
}
.wp-together-count {
  font-size: 12px;
  color: #7dd3fc;
}

.wp-center {
  position: absolute;
  inset: 0;
  z-index: 15;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  pointer-events: none;
}
/* 移动端上下双钮（友站 f_10s）：上彩虹胶囊 157×46、下深色胶囊
   119×42，纵向居中、间距 12px */
.wp-start-stack {
  pointer-events: auto;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 12px;
}
.wp-start-pill {
  pointer-events: auto;
  display: inline-flex;
  align-items: center;
  height: 46px;
  border-radius: 23px;
  padding: 2px;
  background: var(--ax-rainbow, linear-gradient(135deg, #a4de91 0%, #3cdce7 10%, #f5c165 18%, #e8766f 26%, rgba(159, 177, 255, 0.28) 48%, rgba(157, 124, 195, 0.10) 70%, rgba(157, 124, 195, 0) 100%));
  box-shadow: var(--ax-glass-slab-shadow);
}
.wp-start-main {
  height: 100%;
  min-width: 157px;
  justify-content: center;
  border: none;
  background: var(--ax-glass-btn-d);
  backdrop-filter: var(--ax-glass-slab-filter);
  -webkit-backdrop-filter: var(--ax-glass-slab-filter);
  color: #fff;
  font-size: 16px;
  font-weight: 600;
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  gap: 8px;
  border-radius: 21px;
  padding: 0 24px;
}
/* 下钮「从头播放」：深色胶囊 119×42、细浅边、白字 15px */
.wp-start-restart {
  height: 42px;
  min-width: 119px;
  padding: 0 20px;
  border-radius: 21px;
  border: 1px solid rgba(255, 255, 255, 0.25);
  background: rgba(0, 0, 0, 0.35);
  backdrop-filter: var(--ax-glass-pill-filter);
  -webkit-backdrop-filter: var(--ax-glass-pill-filter);
  color: #fff;
  font-size: 15px;
  font-weight: 500;
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
}
.wp-start-icon {
  fill: #fff;
}

/* 续播选择层（四项细节 #1）：有未看完进度时，画面与中控层之间压一层
   薄暗罩，把两个选择从海报里托出（不模糊、不动画，防重影契约） */
.wp-resume-scrim {
  position: absolute;
  inset: 0;
  z-index: 13;
  background: rgba(0, 0, 0, 0.34);
  pointer-events: none;
}
/* 「从 mm:ss 继续」：主钮下的一行小字，标出续播点 */
.wp-start-resume {
  margin: 0;
  font-size: 13px;
  color: rgba(255, 255, 255, 0.72);
  text-shadow: 0 1px 8px rgba(0, 0, 0, 0.5);
  font-variant-numeric: tabular-nums;
}
/* 桌面版同一行（放在文案与「从头播放」之间） */
.wp-start-resume-desk {
  display: none;
  margin: -4px 0 0;
  font-size: 14px;
  color: rgba(255, 255, 255, 0.78);
  text-shadow: 0 1px 8px rgba(0, 0, 0, 0.45);
  font-variant-numeric: tabular-nums;
}

/* 桌面端大圆形彩虹环播放键（Check 批 C #17）：移动端默认隐藏，
   只在 min-width: 768px 显示，移动端继续用上方的横向胶囊 */
.wp-start-ring,
.wp-start-label,
.wp-start-restart-text {
  display: none;
}

/* 播放信息叠显（差距 #17）：键值小字叠在画面左上（顶栏下方），不挡操作 */
.wp-info-overlay {
  position: absolute;
  top: calc(64px + env(safe-area-inset-top));
  left: 14px;
  z-index: 18;
  margin: 0;
  padding: 10px 12px;
  border-radius: 12px;
  background: var(--ax-glass-d);
  backdrop-filter: var(--ax-glass-pill-filter);
  -webkit-backdrop-filter: var(--ax-glass-pill-filter);
  box-shadow: var(--ax-glass-pill-shadow);
  font-size: 12px;
  line-height: 1.55;
  pointer-events: none;
  max-width: min(78vw, 340px);
}
.wp-info-line {
  display: flex;
  gap: 10px;
}
.wp-info-line dt {
  flex: none;
  color: rgba(255, 255, 255, 0.5);
}
.wp-info-line dd {
  margin: 0;
  color: #fff;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.wp-meta {
  position: absolute;
  left: 16px;
  bottom: calc(22px + env(safe-area-inset-bottom));
  z-index: 12;
  max-width: 58%;
  pointer-events: none;
  text-shadow: 0 1px 10px rgba(0, 0, 0, 0.85);
}
.wp-meta-ep {
  margin: 0 0 4px;
  font-size: 13px;
  color: rgba(255, 255, 255, 0.65);
}
.wp-meta-title {
  margin: 0;
  /* D1-09：标题用无衬线特粗，不用衬线；友站 f_10s 约 34px 粗体两行 */
  font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, 'PingFang SC',
    'Hiragino Sans GB', 'Microsoft YaHei', sans-serif;
  font-size: 34px;
  line-height: 1.25;
  font-weight: 700;
}
.wp-spec {
  position: absolute;
  right: 16px;
  bottom: calc(22px + env(safe-area-inset-bottom));
  z-index: 12;
  max-width: 40%;
  text-align: right;
  pointer-events: none;
  text-shadow: 0 1px 10px rgba(0, 0, 0, 0.85);
}
.wp-spec-head {
  margin: 0;
  font-size: 14px;
  font-weight: 700;
}
.wp-chips-r {
  justify-content: flex-end;
  margin-top: 6px;
}
.wp-spec-bit {
  margin: 6px 0 0;
  font-size: 12px;
  color: rgba(255, 255, 255, 0.55);
}
.wp-chips {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-top: 10px;
}
.wp-chip {
  font-size: 11px;
  font-weight: 600;
  letter-spacing: 0.02em;
  border: 1px solid rgba(255, 255, 255, 0.3);
  border-radius: 6px;
  padding: 2px 7px;
  background: rgba(0, 0, 0, 0.35);
}

/* 准备播放中央卡（照友站逐帧量测，视口 390 CSS px 换算）：
   卡宽 = 屏宽 − 两侧各 20px 边距（实测占比 89.8%），内边距 16px 20px，
   垂直居中、状态行出现时上下对称长高。
   质感口径（2026-11-18 友站桌面补测实测改定）：圆角 20px、近黑实底
   （内底采样 rgb 3–6，非透底玻璃）＋顶部渐变高光＋底部亮线，
   仅保留 float 档外阴影束（辉光/投影）；实底下 backdrop 无视觉
   作用，已摘除。
   包裹层不拦截点击：准备态下顶栏「一起看」等控件仍可操作。 */
.wp-seeking {
  position: absolute;
  left: 50%;
  top: 50%;
  transform: translate(-50%, -50%);
  z-index: 14;
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 18px;
  border-radius: 999px;
  /* 实色深底（弹窗/浮层实色口径），不使用 backdrop-filter */
  background: rgba(10, 10, 13, 0.92);
  color: #fff;
  font-size: 13px;
  pointer-events: none;
}
.wp-seeking-state {
  opacity: 0.65;
  font-size: 11px;
  font-variant-numeric: tabular-nums;
}
/* 诊断区（seek 取证轮，2026-11-25）：seeking 胶囊下方常驻一块、
   错误页内嵌一块；纯文本、等宽小字，可截图读到。 */
.wp-diag {
  position: absolute;
  left: 50%;
  top: calc(50% + 46px);
  transform: translateX(-50%);
  z-index: 14;
  width: min(92vw, 560px);
  padding: 10px 12px;
  border-radius: 10px;
  background: rgba(10, 10, 13, 0.92);
  color: rgba(255, 255, 255, 0.85);
  font-family: ui-monospace, monospace;
  font-size: 11px;
  line-height: 1.7;
  text-align: left;
  pointer-events: none;
  white-space: pre-wrap;
  word-break: break-all;
}
.wp-diag p {
  margin: 0;
  max-width: none;
  font-size: 11px;
  line-height: 1.7;
  color: rgba(255, 255, 255, 0.85);
}
.wp-diag--inline {
  position: static;
  transform: none;
  margin-top: 4px;
}
.wp-prep-wrap {
  position: absolute;
  inset: 0;
  z-index: 14;
  display: flex;
  align-items: center;
  justify-content: center;
  pointer-events: none;
}
.wp-prep {
  width: calc(100% - 40px);
  max-width: 348px;
  /* 友站准备卡（研究 §2.2，约 348×137）：深色面板底 #060407＋细亮
     边框、圆角 13，无顶部渐变高光、无底部亮线（2026-12-11 一律学友站；
     旧 20px 圆角/高光/亮线为本站自加，见 textureTokens W11–W14 更新） */
  background: #060407;
  border: 1px solid rgba(255, 255, 255, 0.14);
  border-radius: 13px;
  /* 内边距 20px：卡总高须落到研究约 137（标题 22.1＋状态 20.3＋提示两行
     37.2＋行距 16＋边框 2＋上下内边距 40 ＝ 137.6）；行距/字号已对上
     研究值，余量只能落在内边距（内边距本身录屏未量出）。 */
  padding: 20px 20px;
  box-shadow: var(--ax-glass-float-shadow);
}
.wp-prep-head {
  display: flex;
  align-items: center;
  gap: 10px;
  font-size: 17px;
  line-height: 1.3;
}
.wp-prep-step {
  margin: 9px 0 0;
  font-size: 14px;
  line-height: 1.45;
  color: rgba(255, 255, 255, 0.65);
}
.wp-prep-hint {
  margin: 7px 0 0;
  font-size: 12px;
  line-height: 1.55;
  color: rgba(255, 255, 255, 0.45);
}

/* 缓冲转圈（友站加载态形态）：白弧＋深色圆底，屏幕正中 */
.wp-buffering {
  position: absolute;
  left: 50%;
  top: 50%;
  transform: translate(-50%, -50%);
  z-index: 16;
  width: 54px;
  height: 54px;
  border-radius: 50%;
  background: rgba(8, 8, 12, 0.62);
  box-shadow: inset 0 0 0 1px rgba(255, 255, 255, 0.08);
  color: #fff;
  display: flex;
  align-items: center;
  justify-content: center;
  pointer-events: none;
}

.wp-lock {
  position: absolute;
  left: max(10px, env(safe-area-inset-left));
  top: 50%;
  transform: translateY(-50%);
  z-index: 22;
  /* 友站锁钮 Ø43（研究 §2.2） */
  width: 43px;
  height: 43px;
  border-radius: 50%;
  border: 1px solid var(--ax-glass-border);
  background: var(--ax-glass-d);
  backdrop-filter: var(--ax-glass-pill-filter);
  -webkit-backdrop-filter: var(--ax-glass-pill-filter);
  box-shadow: var(--ax-glass-pill-shadow);
  color: #fff;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
}

.wp-bar {
  position: absolute;
  left: 50%;
  transform: translateX(-50%);
  bottom: calc(14px + env(safe-area-inset-bottom));
  z-index: 20;
  width: min(680px, calc(100% - 24px - env(safe-area-inset-left) - env(safe-area-inset-right)));
  /* 友站控制条（研究 §2.2/§4，约 364×95）：实底 #060409＋细边、
     圆角 22；实底下 backdrop 无视觉作用，摘除（textureTokens W8 更新） */
  background: #060409;
  border: 1px solid rgba(255, 255, 255, 0.08);
  border-radius: 22px;
  /* 条高推导（边框各 1px）：上 padding 11 ＋ 进度行 24（触摸热区高）＋
     行距 9 ＋ 钮行 38 ＋ 下 padding 11 ＋ 边框 2 ＝ 95，对上研究 §3 的约 95；
     轨中心到钮行中心 ＝ 12（进度行半高）＋ 9 ＋ 19（钮行半高）＝ 40，
     对上研究 §4.1 的约 40 CSS px。手机（≤767px）单排行距改 3px，
     钮行 44（触屏热区）＝ 总高仍约 95，见文末媒体查询。 */
  padding: 11px 16px 11px;
  box-shadow: var(--ax-glass-slab-shadow);
}
.wp-bar-progress {
  display: flex;
  align-items: center;
  gap: 10px;
}
.wp-time {
  /* 友站时间字号推算约 15–16px（研究 §4.1，字形高 11.4 CSS px） */
  font-size: 15px;
  color: rgba(255, 255, 255, 0.8);
  min-width: 40px;
  text-align: center;
  font-variant-numeric: tabular-nums;
}
.wp-progress-wrap {
  position: relative;
  flex: 1;
  min-width: 0;
  display: flex;
  align-items: center;
}
/* ---------- 进度条微动效（线 C，2026-12-28） ----------
   轨道视觉高 4px、未播段 #302E33、已播段白（友站实测口径不变），
   改由下面两个自绘层承接：悬停/拖动时轨道 scaleY 平滑加粗（2×→7px）、
   滑块圆点弹性放大＋柔光、时刻气泡跟随；原生 range 只留命中/键盘，
   轨道与滑块透明（拖动映射、键盘步进与旧版完全一致）。 */
.wp-track {
  position: absolute;
  left: 0;
  right: 0;
  top: 50%;
  height: 4px;
  margin-top: -2px;
  border-radius: 999px;
  background: #302e33;
  overflow: hidden;
  pointer-events: none;
  z-index: 1;
  transform: scaleY(1);
  transition: transform 0.24s var(--ax-ease-spring-soft);
}
.wp-track__fill {
  position: absolute;
  inset: 0;
  border-radius: inherit;
  background: #fff;
  transform-origin: left center;
  transition: transform 0.14s linear;
}
.wp-progress-wrap.is-hover .wp-track,
.wp-progress-wrap.is-drag .wp-track {
  transform: scaleY(1.75);
}
.wp-progress-wrap.is-drag .wp-track__fill {
  transition: none;
}
/* 自绘滑块圆点：友站 Ø12 #F3F2F7，悬停 1.3×、拖动 1.65×（弹性），
   松手走带轻微过冲的阻尼曲线收回；拖动时内圈光晕散开 */
.wp-thumb {
  position: absolute;
  top: 50%;
  left: 0;
  width: 12px;
  height: 12px;
  border-radius: 50%;
  background: #f3f2f7;
  box-shadow: var(--ax-shadow-thumb-d);
  transform: translate(-50%, -50%) scale(1);
  transition:
    left 0.12s linear,
    transform 0.32s cubic-bezier(0.34, 1.4, 0.64, 1);
  pointer-events: none;
  z-index: 2;
}
.wp-thumb::before {
  content: "";
  position: absolute;
  inset: -9px;
  border-radius: 50%;
  background: radial-gradient(circle, rgba(255, 255, 255, 0.34) 0%, rgba(255, 255, 255, 0) 62%);
  opacity: 0;
  transform: scale(0.5);
  transition:
    transform 0.28s var(--ax-ease-spring-soft),
    opacity 0.2s ease;
  pointer-events: none;
}
.wp-progress-wrap.is-hover .wp-thumb {
  transform: translate(-50%, -50%) scale(1.3);
}
.wp-progress-wrap.is-drag .wp-thumb {
  transform: translate(-50%, -50%) scale(1.65);
  transition:
    left 0s linear,
    transform 0.2s var(--ax-ease-spring);
}
.wp-progress-wrap.is-drag .wp-thumb::before {
  transform: scale(1);
  opacity: 1;
}
.wp-progress {
  position: relative;
  z-index: 3;
  flex: 1;
  min-width: 0;
  -webkit-appearance: none;
  appearance: none;
  height: 4px;
  border-radius: 2px;
  margin: 0;
  /* 原生轨道/滑块透明：可视部分交给 .wp-track / .wp-thumb（才有弹性放大） */
  background: transparent;
  outline: none;
  cursor: pointer;
}
.wp-progress::-webkit-slider-runnable-track {
  background: transparent;
  height: 4px;
}
.wp-progress::-webkit-slider-thumb {
  -webkit-appearance: none;
  width: 12px;
  height: 12px;
  border-radius: 50%;
  background: transparent;
  border: none;
  box-shadow: none;
}
.wp-progress::-moz-range-track {
  background: transparent;
  height: 4px;
}
.wp-progress::-moz-range-thumb {
  width: 12px;
  height: 12px;
  border-radius: 50%;
  background: transparent;
  border: none;
}
.wp-progress:focus-visible {
  outline: 2px solid rgba(255, 255, 255, 0.55);
  outline-offset: 4px;
  border-radius: 999px;
}
/* 章节刻度：1px 竖线骑在轨道上（12px 高），半透明白，不抢滑块视觉 */
.wp-chap-tick {
  position: absolute;
  top: 50%;
  width: 1px;
  height: 12px;
  margin-left: -0.5px;
  transform: translateY(-50%);
  background: rgba(255, 255, 255, 0.55);
  box-shadow: 0 0 0 1px rgba(0, 0, 0, 0.25);
  pointer-events: none;
  z-index: 2;
}
/* 章节提示 / 时刻气泡：悬停/拖动时浮在轨道上方，柔和浮现＋跟随移动 */
.wp-chap-tip,
.wp-seek-bubble {
  position: absolute;
  /* 抬到控制条上方浮在画面上（贴着轨道放会与控制条同色、看不出是气泡） */
  bottom: calc(100% + 30px);
  transform: translateX(-50%);
  height: 26px;
  padding: 0 10px;
  border-radius: 8px;
  background: rgba(10, 10, 13, 0.94);
  border: 1px solid rgba(255, 255, 255, 0.14);
  box-shadow: 0 8px 22px rgba(0, 0, 0, 0.35);
  font-size: 12px;
  line-height: 1.3;
  white-space: nowrap;
  pointer-events: none;
  z-index: 4;
  transition: left 0.09s linear;
}
.wp-chap-tip {
  display: inline-flex;
  align-items: baseline;
  gap: 6px;
  max-width: min(70vw, 260px);
}
.wp-chap-tip-title {
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
}
.wp-chap-tip-at {
  color: rgba(255, 255, 255, 0.6);
  font-variant-numeric: tabular-nums;
}
/* 无章节时的时刻码气泡（线 C）：跟随滑块位置（left 行内绑定，两端已在 JS 夹到 6%–94%） */
.wp-seek-bubble {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  color: #fff;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}
/* 气泡浮现/收回（线 C）：入场 0.26s 带轻微回弹，离场 0.24s 阻尼收起 */
.wp-bubble-enter-active {
  transition:
    opacity 0.16s ease,
    transform 0.26s var(--ax-ease-spring-soft);
}
.wp-bubble-leave-active {
  transition:
    opacity 0.16s ease,
    transform 0.24s cubic-bezier(0.4, 0, 0.2, 1);
}
.wp-bubble-enter-from,
.wp-bubble-leave-to {
  opacity: 0;
  transform: translate(-50%, 6px) scale(0.85);
}
@media (min-width: 768px) {
  /* 桌面控制条更矮、进度行贴近条顶：再多抬 22px 才出得来 */
  .wp-chap-tip,
  .wp-seek-bubble {
    bottom: calc(100% + 52px);
  }
}
/* 房主独控（G-189）：成员视角进度条不可拖，置灰 */
.wp-progress:disabled {
  opacity: 0.45;
  cursor: default;
}
.wp-progress-wrap.is-disabled .wp-thumb {
  opacity: 0.45;
}
.wp-bar-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  /* 行距 9px：与 .wp-bar 上下 padding 11px 配合，条高 95、轨中心到钮行
     中心 40（见 .wp-bar 注释推导；研究 §4.1）。 */
  margin-top: 9px;
  gap: 8px;
}
.wp-bar-group {
  display: flex;
  align-items: center;
  gap: 4px;
}
/* 主组（后退 10 / 播放 / 前进 10）与工具组（选集/弹幕/字幕/静音/设置/全屏）：
   桌面同一行左右分列、9 钮齐全；手机（≤767px）两组拆平为同一排 7 钮
   （选集/静音收起，见 wp-bar-hide-m），space-between 均分，条高对齐
   友站约 95px（上 11 ＋ 进度行 24 ＋ 行距 3 ＋ 钮行 44 ＋ 下 11 ＋ 边框 2） */
.wp-bar-group--transport {
  gap: 10px;
}
.wp-bar-group--tools {
  gap: 2px;
}
@media (max-width: 767px) {
  .wp-bar-row {
    flex-direction: row;
    align-items: center;
    justify-content: space-between;
    /* 行距 3px：44px 触屏热区下条高保持 95（桌面 9px 行距配 38px 钮） */
    margin-top: 3px;
    gap: 0;
  }
  /* 两组拆平：7 个钮都成为 .wp-bar-row 的直接 flex 项，由父级 space-between
     均分；内宽 332 时 7×44＝308，余 24 由 6 个间隙各 4px 吸收，不溢出 */
  .wp-bar-group {
    display: contents;
  }
  /* 手机单排收起的两钮（选集在设置面板内；静音在设置面板「播放」段）。
     选择器带上 .wp-bar .wp-icon：后面的 .wp-icon{display:inline-flex}
     同权重且靠后，裸类会被它顶回来（实测 9 钮挤成 0 间隙） */
  .wp-bar .wp-icon.wp-bar-hide-m {
    display: none;
  }
  /* 音量条整组（静音钮＋音量条）手机收起：静音在设置面板「播放」段 */
  .wp-bar .wp-vol {
    display: none;
  }
}
/* 10 秒快进退：图标里叠一个 10 字（与常见播放器口径一致） */
.wp-skip {
  position: relative;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}
.wp-skip-num {
  position: absolute;
  inset: 0;
  display: grid;
  place-items: center;
  font-size: 8px;
  font-weight: 700;
  line-height: 1;
  transform: translateY(1.5px);
}
.wp-icon {
  width: 38px;
  height: 38px;
  border: none;
  border-radius: 50%;
  background: transparent;
  color: #fff;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
  position: relative;
}
.wp-icon:hover {
  background: rgba(255, 255, 255, 0.1);
}
.wp-icon:disabled {
  opacity: 0.3;
  cursor: default;
}
/* 房主独控（G-189）：成员视角播放/暂停钮不可操作态（点击给提示，
   不用 disabled 是为了保留点击反馈） */
.wp-icon--locked {
  opacity: 0.35;
}
.wp-icon:disabled:hover {
  background: transparent;
}
/* 激活态图标带圆底（照录屏：激活者白圆底黑图标；白圆底＝对应弹层
   正开着，见模板 :class 绑定） */
.wp-icon.on {
  background: rgba(255, 255, 255, 0.92);
  color: #111;
}
.wp-danmaku-txt {
  font-size: 14px;
  font-weight: 700;
  line-height: 1;
}
.wp-danmaku-btn.off {
  color: rgba(255, 255, 255, 0.45);
}
/* ---------- 音量条（线 C，2026-12-28，仅桌面） ----------
   静音钮右紧跟一条 66px 自绘音量条：4px 细轨悬停/拖动加粗到 6.4px、
   Ø10 圆点悬停 1.3×/拖动 1.55× 弹性放大、上方百分比气泡跟随浮现、
   松手阻尼收回。命中/键盘仍由内部 range 输入框承担（透明滑块）。 */
.wp-vol {
  display: inline-flex;
  align-items: center;
  height: 38px;
}
.wp-vol-slider {
  position: relative;
  display: inline-flex;
  align-items: center;
  width: 66px;
  height: 38px;
  margin-left: -2px;
  padding: 0 4px;
  box-sizing: border-box;
}
.wp-vol-rail {
  position: relative;
  display: flex;
  align-items: center;
  flex: 1;
  height: 16px;
}
.wp-vol-track {
  position: relative;
  flex: 1;
  height: 4px;
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.24);
  overflow: hidden;
  pointer-events: none;
  transform: scaleY(1);
  transition: transform 0.24s var(--ax-ease-spring-soft);
}
.wp-vol-fill {
  position: absolute;
  inset: 0;
  border-radius: inherit;
  background: #f3f2f7;
  transform-origin: left center;
  transition: transform 0.14s linear;
}
.wp-vol-slider.is-drag .wp-vol-fill {
  transition: none;
}
.wp-vol-thumb {
  position: absolute;
  top: 50%;
  left: 0;
  width: 10px;
  height: 10px;
  margin-top: -5px;
  margin-left: -5px;
  border-radius: 50%;
  background: #f3f2f7;
  box-shadow: var(--ax-shadow-thumb-d);
  pointer-events: none;
  transform: scale(1);
  transition:
    left 0.12s linear,
    transform 0.32s cubic-bezier(0.34, 1.4, 0.64, 1);
  z-index: 2;
}
.wp-vol-slider:hover .wp-vol-track,
.wp-vol-slider.is-drag .wp-vol-track {
  transform: scaleY(1.6);
}
.wp-vol-slider:hover .wp-vol-thumb {
  transform: scale(1.3);
}
.wp-vol-slider.is-drag .wp-vol-thumb {
  transform: scale(1.55);
  transition:
    left 0s linear,
    transform 0.2s var(--ax-ease-spring);
}
.wp-vol-slider.is-off {
  opacity: 0.45;
}
.wp-vol-slider.is-off .wp-vol-thumb {
  cursor: default;
}
.wp-vol-input {
  position: absolute;
  left: 0;
  right: 0;
  top: 50%;
  height: 22px;
  margin: -11px 0 0;
  width: 100%;
  -webkit-appearance: none;
  appearance: none;
  background: transparent;
  outline: none;
  cursor: pointer;
  z-index: 3;
  padding: 0;
}
.wp-vol-input:disabled {
  cursor: default;
}
.wp-vol-input::-webkit-slider-runnable-track {
  background: transparent;
  height: 4px;
}
.wp-vol-input::-webkit-slider-thumb {
  -webkit-appearance: none;
  width: 10px;
  height: 10px;
  border-radius: 50%;
  background: transparent;
  border: none;
}
.wp-vol-input::-moz-range-track {
  background: transparent;
}
.wp-vol-input::-moz-range-thumb {
  width: 10px;
  height: 10px;
  border-radius: 50%;
  background: transparent;
  border: none;
}
.wp-vol-input:focus-visible {
  outline: none;
}
/* 百分比气泡：悬停 / 拖动 / 键盘聚焦时浮现跟随，离开或松手后阻尼收回。
   气泡悬在控制条上方（同进度气泡口径），不压进度轨；相对音量轨道定位：
   rail 高 16 居滑块中央（钮行顶 ≈ 条顶 + 44），+56 刚好浮到条顶上方 */
.wp-vol-bubble {
  position: absolute;
  bottom: calc(100% + 56px);
  left: 0;
  transform: translate(-50%, 5px) scale(0.85);
  opacity: 0;
  padding: 3px 7px;
  border-radius: 7px;
  background: rgba(10, 10, 13, 0.94);
  border: 1px solid rgba(255, 255, 255, 0.16);
  box-shadow: 0 6px 18px rgba(0, 0, 0, 0.35);
  color: #fff;
  font-size: 11px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
  line-height: 1.2;
  white-space: nowrap;
  pointer-events: none;
  transition:
    opacity 0.22s cubic-bezier(0.4, 0, 0.2, 1),
    transform 0.24s cubic-bezier(0.4, 0, 0.2, 1),
    left 0.06s linear;
  z-index: 5;
}
.wp-vol-slider:hover .wp-vol-bubble,
.wp-vol-slider.is-drag .wp-vol-bubble,
.wp-vol-input:focus-visible ~ .wp-vol-bubble {
  opacity: 1;
  transform: translate(-50%, 0) scale(1);
  transition:
    opacity 0.14s ease,
    transform 0.26s var(--ax-ease-spring-soft),
    left 0.06s linear;
}
.wp-vol-input:focus-visible ~ .wp-vol-bubble {
  border-color: rgba(255, 255, 255, 0.4);
}
@media (prefers-reduced-motion: reduce) {
  .wp-track,
  .wp-track__fill,
  .wp-thumb,
  .wp-thumb::before,
  .wp-vol-track,
  .wp-vol-fill,
  .wp-vol-thumb,
  .wp-vol-bubble,
  .wp-chap-tip,
  .wp-seek-bubble {
    transition: none;
  }
  .wp-bubble-enter-active,
  .wp-bubble-leave-active {
    transition: opacity 0.15s ease;
  }
}
/* 触屏（pointer: coarse）：控制钮点击热区 ≥44×44（四项细节 #4）。
   图标本身仍是 18px，只放大命中盒——手指好按，视觉不撑大控制条。 */
@media (pointer: coarse) {
  .wp-icon {
    width: 44px;
    height: 44px;
  }
}
/* 桌面悬停提示：悬停/聚焦时在钮上方浮出「动作（快捷键）」，
   与设置面板的快捷键表同一套文案；触屏不渲染（没有悬停态） */
@media (hover: hover) and (pointer: fine) {
  .wp-icon[data-tip]::after {
    content: attr(data-tip);
    position: absolute;
    bottom: calc(100% + 8px);
    left: 50%;
    transform: translateX(-50%);
    padding: 5px 9px;
    border-radius: 8px;
    background: rgba(10, 10, 13, 0.94);
    border: 1px solid rgba(255, 255, 255, 0.14);
    color: #fff;
    font-size: 12px;
    font-weight: 500;
    line-height: 1.2;
    white-space: nowrap;
    opacity: 0;
    visibility: hidden;
    pointer-events: none;
    transition: opacity 0.15s ease;
    z-index: 5;
  }
  .wp-icon[data-tip]:hover::after,
  .wp-icon[data-tip]:focus-visible::after {
    opacity: 1;
    visibility: visible;
  }
}

/* 站内弹幕层：按设置只占画面上部（顶部 1/3 / 半屏 / 全屏），
   不挡点击；全屏档的底部字幕带由 dmLayout() 预留，行位置不进入 */
.wp-dm-layer {
  position: absolute;
  left: 0;
  right: 0;
  top: 0;
  height: 100%;
  z-index: 8;
  overflow: hidden;
  pointer-events: none;
}
.wp-dm-layer.third {
  height: 34%;
}
.wp-dm-layer.half {
  height: 50%;
}
.wp-dm-item {
  position: absolute;
  left: 0;
  white-space: nowrap;
  color: #fff;
  font-weight: 600;
  line-height: 1.3;
  text-shadow:
    0 1px 2px rgba(0, 0, 0, 0.9),
    1px 0 2px rgba(0, 0, 0, 0.9),
    -1px 0 2px rgba(0, 0, 0, 0.9),
    0 -1px 2px rgba(0, 0, 0, 0.9);
  animation-name: wp-dm-fly;
  animation-timing-function: linear;
  animation-fill-mode: forwards;
  will-change: left, transform;
}
@keyframes wp-dm-fly {
  from {
    left: 100%;
    transform: translateX(0);
  }
  to {
    left: 0;
    transform: translateX(-100%);
  }
}

/* 弹幕发送行（2026-12-14 删除）：播放器只留弹幕开关/展示控制，
   不再提供发弹幕输入框 */

.wp-notice {
  position: absolute;
  inset: 0;
  z-index: 25;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 10px;
  padding: 24px;
  text-align: center;
  background: rgba(0, 0, 0, 0.72);
}
.wp-notice-icon {
  color: #f2c14e;
}
.wp-notice h2 {
  margin: 4px 0 0;
  font-size: 20px;
}
.wp-notice p {
  margin: 0;
  max-width: 440px;
  font-size: 14px;
  line-height: 1.7;
  color: rgba(255, 255, 255, 0.7);
}
.wp-notice .wp-notice-sub {
  font-size: 12px;
  color: rgba(255, 255, 255, 0.45);
}
.wp-notice-actions {
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  gap: 10px;
  margin-top: 10px;
}
.wp-notice-btn {
  border: 1px solid rgba(255, 255, 255, 0.25);
  background: transparent;
  color: #fff;
  font-size: 14px;
  padding: 10px 22px;
  border-radius: 999px;
  cursor: pointer;
}
.wp-notice-primary {
  background: #fff;
  color: #111;
  border-color: #fff;
  font-weight: 600;
}

.wp-toast {
  position: absolute;
  top: calc(64px + env(safe-area-inset-top));
  left: 50%;
  transform: translateX(-50%);
  z-index: 30;
  margin: 0;
  background: var(--ax-glass-d);
  border: 1px solid var(--ax-glass-border);
  border-radius: 999px;
  padding: 8px 16px;
  backdrop-filter: var(--ax-glass-pill-filter);
  -webkit-backdrop-filter: var(--ax-glass-pill-filter);
  box-shadow: var(--ax-glass-pill-shadow);
  font-size: 13px;
  white-space: nowrap;
  max-width: calc(100% - 32px);
  overflow: hidden;
  text-overflow: ellipsis;
}
.wp-toast-enter-active,
.wp-toast-leave-active {
  transition: opacity 0.25s ease;
}
.wp-toast-enter-from,
.wp-toast-leave-to {
  opacity: 0;
}

/* 软解音频被拦住时的常驻恢复钮：实底深色胶囊＋白字，置于控制条
   上方居中；toast 会消失、此钮一直守到声音真的回来。 */
.wp-audio-blocked {
  position: absolute;
  left: 50%;
  bottom: calc(118px + env(safe-area-inset-bottom));
  transform: translateX(-50%);
  z-index: 25;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 3px;
  border: 1px solid rgba(255, 255, 255, 0.28);
  border-radius: 999px;
  padding: 10px 18px;
  background: rgba(10, 10, 13, 0.94);
  color: #fff;
  font-size: 14px;
  font-weight: 600;
  line-height: 1.2;
  white-space: nowrap;
  cursor: pointer;
}
.wp-audio-blocked-sub {
  font-size: 11px;
  font-weight: 400;
  opacity: 0.75;
}
.wp-audio-blocked:active {
  transform: translateX(-50%) scale(0.96);
  background: rgba(40, 40, 48, 0.96);
}

/* ---------- 手机端手势反馈（App 质感线 3，2026-12-29） ----------
   中央轻 HUD（横滑预览目标时刻 / 竖滑亮度 / 音量 / 长按 2×）与双击
   涟漪：纯 transform/opacity 动效，prefers-reduced-motion 时降级为静态。 */
.wp-hud {
  position: absolute;
  left: 50%;
  top: 50%;
  transform: translate(-50%, -50%);
  z-index: 26;
  min-width: 118px;
  max-width: calc(100% - 64px);
  padding: 13px 22px 14px;
  border-radius: 18px;
  border: 1px solid var(--ax-glass-border);
  background: var(--ax-glass-d);
  backdrop-filter: var(--ax-glass-pill-filter);
  -webkit-backdrop-filter: var(--ax-glass-pill-filter);
  box-shadow: var(--ax-glass-pill-shadow);
  color: #fff;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 3px;
  text-align: center;
  pointer-events: none;
}
.wp-hud-enter-active,
.wp-hud-leave-active {
  transition: opacity 0.16s ease, transform 0.16s ease;
}
.wp-hud-enter-from,
.wp-hud-leave-to {
  opacity: 0;
  transform: translate(-50%, -50%) scale(0.94);
}
.wp-hud-label {
  font-size: 11px;
  font-weight: 600;
  letter-spacing: 0.08em;
  color: rgba(255, 255, 255, 0.62);
  line-height: 1.2;
}
.wp-hud-main {
  font-size: 26px;
  font-weight: 700;
  font-variant-numeric: tabular-nums;
  line-height: 1.2;
  letter-spacing: -0.01em;
}
.wp-hud-sub {
  font-size: 12px;
  font-weight: 500;
  font-variant-numeric: tabular-nums;
  color: rgba(255, 255, 255, 0.78);
  line-height: 1.2;
}
.wp-hud-bar {
  width: 96px;
  height: 4px;
  margin-top: 5px;
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.16);
  overflow: hidden;
}
.wp-hud-fill {
  display: block;
  width: 100%;
  height: 100%;
  border-radius: inherit;
  background: #fff;
  transform-origin: left center;
  transition: transform 0.06s linear;
}
.wp-ripple {
  position: absolute;
  z-index: 27;
  transform: translate(-50%, -50%);
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 7px;
  pointer-events: none;
  animation: wp-ripple-pop 0.62s cubic-bezier(0.2, 0.7, 0.2, 1) both;
}
.wp-ripple-disc {
  width: 64px;
  height: 64px;
  border-radius: 50%;
  border: 1px solid var(--ax-glass-border);
  background: var(--ax-glass-d);
  backdrop-filter: var(--ax-glass-pill-filter);
  -webkit-backdrop-filter: var(--ax-glass-pill-filter);
  box-shadow: var(--ax-glass-pill-shadow);
  color: #fff;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}
.wp-ripple-text {
  padding: 2px 8px;
  border-radius: 999px;
  background: rgba(0, 0, 0, 0.5);
  color: #fff;
  font-size: 12px;
  font-weight: 600;
  line-height: 1.4;
  white-space: nowrap;
}
@keyframes wp-ripple-pop {
  0% {
    opacity: 0;
    transform: translate(-50%, -50%) scale(0.72);
  }
  18% {
    opacity: 1;
    transform: translate(-50%, -50%) scale(1.04);
  }
  32% {
    transform: translate(-50%, -50%) scale(1);
  }
  75% {
    opacity: 1;
  }
  100% {
    opacity: 0;
    transform: translate(-50%, -50%) scale(1.16);
  }
}

/* 播放器内按钮轻量按压态（触屏与桌面统一）：只做缩放 / 提亮，不改布局；
   .wp-lock 与 .wp-audio-blocked 自带居中位移（translate），单独保留 */
.wp-back,
.wp-together,
.wp-lock,
.wp-start-main,
.wp-start-restart,
.wp-notice-btn,
.wp-icon,
.wp-start-ring {
  transition: transform 0.12s ease, filter 0.12s ease, background-color 0.12s ease;
}
.wp-back:active,
.wp-together:active,
.wp-start-main:active,
.wp-start-restart:active,
.wp-notice-btn:active,
.wp-icon:active {
  transform: scale(0.93);
  filter: brightness(1.18);
}
.wp-icon:active {
  background: rgba(255, 255, 255, 0.16);
}
.wp-lock:active {
  transform: translateY(-50%) scale(0.92);
  background: rgba(40, 40, 48, 0.94);
}
.wp-start-ring:active {
  transform: scale(0.96);
  filter: brightness(1.15);
}
@media (prefers-reduced-motion: reduce) {
  .wp-ripple {
    animation: none;
    opacity: 1;
  }
  .wp-hud-enter-active,
  .wp-hud-leave-active,
  .wp-dim,
  .wp-hud-fill {
    transition: none;
  }
}

@media (max-width: 767px) {
  /* 手机皮肤（2026-12-11 一律学友站修订）：控制条按友站实测——
     进度条只留 23px 高作触摸热区（轨道仍由 background-size 画成
     4px 细轨）、时间字 15px、图标钮 38px（激活态不再放大）。
     旧 23px 粗轨 / 44px 钮 / 48px 激活态 / 44px 一起看均为本站
     自加，已删。 */
  .wp-progress {
    height: 23px;
    border-radius: 2px;
  }
}

@media (min-width: 768px) {
  /* 桌面返回胶囊与手机同形（只是在左端留出 28px 边距），
     不再缩成圆钮——顶部栏左右两端对齐口径双端一致 */
  .wp-back {
    height: 38px;
    padding: 0 16px 0 10px;
    border-radius: 19px;
  }
  /* 桌面端中央键：横向胶囊换成大圆形彩虹环（Check 批 C #17）——
     外圈 3px 彩虹渐变（与 --ax-rainbow 正典同口径），内圆深色毛玻璃；
     下方文案与“从头播放”小钮沿用同一份文案/行为逻辑 */
  .wp-start-stack {
    display: none;
  }
  .wp-start-ring {
    pointer-events: auto;
    display: flex;
    align-items: center;
    justify-content: center;
    width: 112px;
    height: 112px;
    border: none;
    border-radius: 50%;
    padding: 3px;
    background: var(--ax-rainbow, linear-gradient(135deg, #a4de91 0%, #3cdce7 10%, #f5c165 18%, #e8766f 26%, rgba(159, 177, 255, 0.28) 48%, rgba(157, 124, 195, 0.10) 70%, rgba(157, 124, 195, 0) 100%));
    box-shadow: var(--ax-glass-slab-shadow);
    cursor: pointer;
  }
  .wp-start-ring:hover {
    filter: brightness(1.12);
  }
  .wp-start-ring:focus-visible {
    outline: 2px solid #fff;
    outline-offset: 4px;
  }
  .wp-start-core {
    display: flex;
    align-items: center;
    justify-content: center;
    width: 100%;
    height: 100%;
    border-radius: 50%;
    background: var(--ax-glass-btn-d);
    backdrop-filter: var(--ax-glass-slab-filter);
    -webkit-backdrop-filter: var(--ax-glass-slab-filter);
    color: #fff;
  }
  .wp-start-label {
    display: block;
    font-size: 16px;
    font-weight: 600;
    color: #fff;
    text-shadow: 0 1px 8px rgba(0, 0, 0, 0.45);
  }
  .wp-start-resume-desk {
    display: block;
  }
  .wp-start-restart-text {
    display: block;
    border: none;
    background: none;
    padding: 0;
    font-size: 14px;
    font-weight: 500;
    color: rgba(255, 255, 255, 0.85);
    cursor: pointer;
  }
  .wp-start-restart-text:hover {
    color: #fff;
  }
  .wp-meta {
    left: 28px;
    bottom: 30px;
  }
  .wp-spec {
    right: 28px;
    bottom: 30px;
  }
  .wp-meta-title {
    font-size: 28px;
  }
}
</style>
