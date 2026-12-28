<template>
  <!-- 播放器弹层外壳（2026-12-11 一律学友站）：友站四弹层全是深色
       玻璃浮动卡（backdrop blur＋半透明底＋细亮边框＋约 13px 圆角），
       不是底部升起的实色大卡、无遮罩罩暗（遮罩罩暗为本站 11-18 旧
       决定，见 textureTokens T5 更新）。位置按弹层分（手机）：
       设置＝右贴边浮动面板（宽 287）；弹幕＝近全宽浮动卡（上 130）；
       字幕＝居中浮动卡（宽 304，上 62）；一起看＝右贴边浮动卡
       （宽 298，上 108）。桌面仍居中卡。点遮罩（透明区）关闭。 -->
  <!-- appear：弹层异步分包（#503）时 chunk 可能在 open 已为 true 后才
       挂载，没有 appear 首次打开直接落定、无入场动效；常驻挂载时
       open=false 首挂不渲染，appear 不影响后续正常 enter。 -->
  <Transition name="wp-sheet" appear>
    <div v-if="open" class="wp-sheet-root" :class="`wp-sheet-root--${variant}`" @click.self="emit('update:open', false)">
      <section class="wp-sheet" :class="`wp-sheet--${variant}`" role="dialog" :aria-label="title">
        <header class="wp-sheet-head">
          <h3 :class="{ 'wp-sheet-head--small': smallTitle }">{{ title }}</h3>
          <button v-if="!hideClose" type="button" class="wp-sheet-x" aria-label="关闭" @click="emit('update:open', false)">
            <X :size="18" />
          </button>
        </header>
        <div class="wp-sheet-body">
          <slot />
        </div>
      </section>
    </div>
  </Transition>
</template>

<script setup lang="ts">
import { X } from 'lucide-vue-next'

const { variant = 'danmaku' } = defineProps<{
  open: boolean
  title: string
  /** 四弹层浮动位置（手机）：settings 设置 / danmaku 弹幕 /
      subtitle 字幕 / together 一起看 */
  variant?: 'settings' | 'danmaku' | 'subtitle' | 'together'
  /** 弹幕弹层：头为小字、无 ✕（友站 f_50s） */
  hideClose?: boolean
  smallTitle?: boolean
}>()
const emit = defineEmits<{ 'update:open': [boolean] }>()
</script>

<style scoped>
.wp-sheet-root {
  position: absolute;
  inset: 0;
  z-index: 40;
  /* 无遮罩：友站弹层外画面不罩暗（f_25s/f_50s/f_60s），根层只作
     点空白关闭的命中区 */
  background: transparent;
  display: flex;
  align-items: flex-end;
  justify-content: center;
}
.wp-sheet {
  width: min(430px, 100%);
  max-height: 78%;
  overflow-y: auto;
  /* 深色玻璃（友站形态）：近黑半透明底＋强模糊＋细亮边框；
     精确底色/透明度/模糊半径录屏无法反推，此处取近黑 0.82＋
     blur 24px saturate 140%，标为近似值 */
  background: rgba(18, 18, 22, 0.82);
  backdrop-filter: blur(24px) saturate(140%);
  -webkit-backdrop-filter: blur(24px) saturate(140%);
  border: 1px solid rgba(255, 255, 255, 0.14);
  border-radius: 13px;
  color: #fff;
  padding: 18px 20px calc(18px + env(safe-area-inset-bottom));
}
@media (min-width: 768px) {
  .wp-sheet-root {
    align-items: center;
    padding: 24px;
  }
  .wp-sheet {
    border-radius: 13px;
    max-height: 84%;
  }
  /* 设置面板内容最长（含快捷键表）：桌面底边贴在控制条上方，
     不压进度条；其余弹层维持居中 */
  .wp-sheet-root--settings {
    align-items: flex-end;
    padding-bottom: 140px;
  }
  .wp-sheet--settings {
    max-height: calc(100vh - 144px);
  }
}
/* 手机四弹层浮动位置（友站实测，390px 口径；控制条高约 95px，
   卡底一律留 120px 不压控制条） */
@media (max-width: 767px) {
  /* 设置：右贴边浮动面板（宽 287，右 19），底边贴在控制条上方
     （控制条两行 146px＋14px 边距 → 预留 170px，面板向上长） */
  .wp-sheet-root--settings {
    align-items: flex-end;
    justify-content: flex-end;
    padding: 24px 19px calc(170px + env(safe-area-inset-bottom));
  }
  .wp-sheet--settings {
    width: 287px;
    max-height: 100%;
    padding-bottom: 18px;
  }
  /* 弹幕：近全宽浮动卡（左 11、宽 344），上 130 */
  .wp-sheet-root--danmaku {
    align-items: flex-start;
    justify-content: flex-start;
    padding: 130px 0 0 11px;
  }
  .wp-sheet--danmaku {
    width: min(344px, calc(100vw - 46px));
    max-height: calc(100% - 130px - 170px);
    padding-bottom: 18px;
  }
  /* 字幕：居中浮动卡（宽 304），上 62 */
  .wp-sheet-root--subtitle {
    align-items: flex-start;
    justify-content: center;
    padding-top: 62px;
  }
  .wp-sheet--subtitle {
    width: min(304px, calc(100vw - 86px));
    max-height: calc(100% - 62px - 170px);
    padding-bottom: 18px;
  }
  /* 一起看：右贴边浮动卡（宽 298，右 19），上 108 */
  .wp-sheet-root--together {
    align-items: flex-start;
    justify-content: flex-end;
    padding: 108px 19px 0;
  }
  .wp-sheet--together {
    width: min(298px, calc(100vw - 92px));
    max-height: calc(100% - 108px - 170px);
    padding-bottom: 18px;
  }
}
/* 物理横屏（手机横拿，视口 844×390 这类窄高比；2026-12-14 真机
   录屏实证）：竖屏那套「上 62 / 130、下 170」的浮层定位是拿 390
   宽的视口推的，进到只有 390 高的横屏里直接把面板压成 90–158px 的
   窄条、文字截断、卡片歪斜。横屏统一改成右侧紧凑浮层：上避顶栏
   52px，下面的控制条由播放器在窄高屏下收起（见 WebPlayerView 的
   .wp-sheet-open），所以只留 14px 边距，卡片自己滚动。
   （全站不再有任何 CSS 90° 伪横屏：这里是用户真把手机横过来时
   的物理视口。） */
@media (max-height: 500px) {
  .wp-sheet-root {
    align-items: center;
    justify-content: flex-end;
    padding: 52px max(20px, env(safe-area-inset-right)) 14px
      max(20px, env(safe-area-inset-left));
  }
  /* 四个变体统一：竖屏的 align/justify 与桌面设置面板的底边预留
     都不许串进横屏 */
  .wp-sheet-root--settings,
  .wp-sheet-root--danmaku,
  .wp-sheet-root--subtitle,
  .wp-sheet-root--together {
    align-items: center;
    justify-content: flex-end;
  }
  .wp-sheet-root--settings {
    padding-bottom: 14px;
  }
  .wp-sheet,
  .wp-sheet--settings,
  .wp-sheet--danmaku,
  .wp-sheet--subtitle,
  .wp-sheet--together {
    width: min(380px, 80%);
    max-height: 100%;
    padding: 14px 16px 16px;
    overflow-y: auto;
    -webkit-overflow-scrolling: touch;
  }
}
.wp-sheet-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 8px;
}
.wp-sheet-head h3 {
  font-size: 17px;
  font-weight: 700;
  margin: 0;
}
/* 弹幕弹层头：小字灰文、无 ✕（友站 f_50s「弹幕」） */
.wp-sheet-head--small {
  font-size: 13px !important;
  font-weight: 400 !important;
  color: rgba(255, 255, 255, 0.55);
}
.wp-sheet-x {
  width: 32px;
  height: 32px;
  border-radius: 50%;
  border: none;
  /* 友站 ✕ 为裸字（f_25s/f_60s：无圆底），不是圆钮 */
  background: transparent;
  color: #fff;
  display: grid;
  place-items: center;
  cursor: pointer;
}
.wp-sheet-enter-active,
.wp-sheet-leave-active {
  transition: opacity 0.22s ease;
}
.wp-sheet-enter-active .wp-sheet,
.wp-sheet-leave-active .wp-sheet {
  transition: transform 0.22s ease;
}
.wp-sheet-enter-from,
.wp-sheet-leave-to {
  opacity: 0;
}
.wp-sheet-enter-from .wp-sheet,
.wp-sheet-leave-to .wp-sheet {
  transform: translateY(12px);
}
</style>
