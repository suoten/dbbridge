<script lang="ts" setup>
import { ref, onMounted } from 'vue'
import {
  Briefcase,
  Database,
  FileCode2,
  RefreshCw,
  ShieldCheck,
  Wrench,
  LifeBuoy,
  MessageCircle,
  Mail,
  CheckCircle2,
} from '@lucide/vue'

// ====================================================================
// 专业服务配置：价格、联系方式只改这里，无需动其他代码
// ====================================================================
const CONTACT = {
  wechat: '', // 微信号（填上即显示）
  qq: '',     // QQ 号
  email: '',  // 邮箱
}

interface ServiceItem {
  icon: any
  title: string
  desc: string
  items: string[]
  price: string
}

// 服务清单：基于工具真实能力，复杂场景人工兜底
const services: ServiceItem[] = [
  {
    icon: Database,
    title: '数据库迁移代做',
    desc: '复杂迁移项目全程实施：异构库互迁、超大表、停机窗口紧张的场景，用本工具 + 人工兜底保障交付。',
    items: ['跨库异构迁移（Oracle/MSSQL/MySQL ↔ PG 系）', '千万级大表并行方案与实施', '分区表/大字段/自定义类型的坑位处理', '迁移前评估与迁移报告'],
    price: '按项目报价',
  },
  {
    icon: FileCode2,
    title: 'SQL 兼容性改造',
    desc: '存量系统迁移中最贵的部分——SQL 与数据库对象的跨库人工改写，工具自动转换不了的部分由我们处理。',
    items: ['存储过程 / 函数跨库改写', '触发器逻辑适配', 'SQL 方言兼容性扫描与评估报告', '信创国产化改造（达梦 / openGauss / 金仓）'],
    price: '按人天计费',
  },
  {
    icon: RefreshCw,
    title: '增量同步方案与部署',
    desc: '生产库持续同步场景的方案设计、部署与调优：基线 + 增量水位线方案，或基于逻辑复制的近实时方案。',
    items: ['同步链路设计与实施', '分区表 / 大字段场景调优', '数据一致性校验与运维交接', '同步异常的远程排查'],
    price: '按项目报价',
  },
  {
    icon: ShieldCheck,
    title: '迁移保障服务',
    desc: '对停机窗口和准确性有硬要求的客户：迁移演练、双向校验、回滚预案，出问题有人兜底。',
    items: ['迁移演练与耗时压测', '行级 / 表级数据一致性校验', '回滚预案设计与演练', '现场 / 远程护航'],
    price: '按次 / 按天',
  },
  {
    icon: LifeBuoy,
    title: '优先技术支持',
    desc: '工具使用的优先响应通道：问题优先定位与修复，复杂问题远程协助。',
    items: ['问题优先响应与修复', '远程协助排查', '版本升级指导', '年度订阅制'],
    price: '年度订阅',
  },
  {
    icon: Wrench,
    title: '定制开发',
    desc: '基于本工具的定制功能开发：新的数据源/目标库适配、企业内部系统集成、专属功能。',
    items: ['新数据库类型适配', '与企业内部系统对接', '专属功能定制', '私有化部署支持'],
    price: '按需求评估',
  },
]

const contactItems = (() => {
  const arr: { icon: any; label: string; value: string }[] = []
  if (CONTACT.wechat) arr.push({ icon: MessageCircle, label: '微信', value: CONTACT.wechat })
  if (CONTACT.qq) arr.push({ icon: MessageCircle, label: 'QQ', value: CONTACT.qq })
  if (CONTACT.email) arr.push({ icon: Mail, label: '邮箱', value: CONTACT.email })
  return arr
})()

const hasContact = ref(false)
onMounted(() => {
  hasContact.value = contactItems.length > 0
})
</script>

<template>
  <div class="service-panel">
    <!-- 头部 -->
    <div class="sp-hero card">
      <div class="sp-hero-icon">
        <Briefcase :size="28" />
      </div>
      <div class="sp-hero-body">
        <h2 class="sp-title">数据库迁移专业服务</h2>
        <p class="sp-subtitle">
          工具免费、永久开源。复杂场景与复杂迁移，由工具作者团队提供实施与兜底服务——
          用工具的人，就是写工具的人。
        </p>
      </div>
    </div>

    <!-- 服务清单 -->
    <div class="sp-grid">
      <div v-for="s in services" :key="s.title" class="sp-card card">
        <div class="sp-card-head">
          <div class="sp-card-icon">
            <component :is="s.icon" :size="18" />
          </div>
          <div class="sp-card-title-wrap">
            <span class="sp-card-title">{{ s.title }}</span>
            <span class="sp-card-price">{{ s.price }}</span>
          </div>
        </div>
        <p class="sp-card-desc">{{ s.desc }}</p>
        <ul class="sp-card-items">
          <li v-for="item in s.items" :key="item">
            <CheckCircle2 :size="13" class="sp-item-check" />
            <span>{{ item }}</span>
          </li>
        </ul>
      </div>
    </div>

    <!-- 联系方式 -->
    <div class="sp-contact card">
      <div class="sp-contact-title">
        <MessageCircle :size="16" />
        <span>联系我们</span>
      </div>
      <div v-if="hasContact" class="sp-contact-list">
        <span v-for="c in contactItems" :key="c.label" class="sp-contact-item">
          <component :is="c.icon" :size="14" />
          <b>{{ c.label }}：</b>{{ c.value }}
        </span>
      </div>
      <p v-else class="sp-contact-empty">
        服务咨询请联系工具作者（本条由发布者在源码 ServicePanel.vue 中配置联系方式）
      </p>
    </div>

    <!-- 免责与定位 -->
    <div class="sp-footnote">
      <p>
        工具本体及其全部现有功能永久免费开源。付费服务针对工具无法完全自动化覆盖的
        复杂场景，由工具作者提供人工实施与保障。所有迁移操作对源库只读。
      </p>
    </div>
  </div>
</template>

<style scoped>
.service-panel {
  max-width: 1100px;
  margin: 0 auto;
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.sp-hero {
  display: flex;
  align-items: center;
  gap: 16px;
  padding: 22px 26px;
  background: linear-gradient(135deg, var(--color-primary), #4f46e5);
  color: #fff;
  border: none;
}

.sp-hero-icon {
  width: 52px;
  height: 52px;
  border-radius: 14px;
  background: rgba(255, 255, 255, 0.18);
  display: flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
}

.sp-title {
  margin: 0;
  font-size: 19px;
  font-weight: 700;
}

.sp-subtitle {
  margin: 4px 0 0;
  font-size: 13px;
  opacity: 0.92;
  line-height: 1.6;
}

.sp-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
  gap: 14px;
}

.sp-card {
  padding: 16px 18px;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.sp-card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.sp-card-icon {
  width: 34px;
  height: 34px;
  border-radius: 9px;
  background: var(--color-primary-light);
  color: var(--color-primary);
  display: flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
}

.sp-card-title-wrap {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
  flex: 1;
  min-width: 0;
}

.sp-card-title {
  font-size: 14px;
  font-weight: 700;
  color: var(--color-text);
  flex: 1;
}

.sp-card-price {
  font-size: 11px;
  font-weight: 600;
  color: var(--color-warning);
  background: var(--color-warning-light);
  padding: 2px 8px;
  border-radius: 10px;
  white-space: nowrap;
}

.sp-card-desc {
  margin: 0;
  font-size: 12px;
  color: var(--color-text-secondary);
  line-height: 1.6;
}

.sp-card-items {
  margin: 0;
  padding: 0;
  list-style: none;
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.sp-card-items li {
  display: flex;
  align-items: flex-start;
  gap: 6px;
  font-size: 12px;
  color: var(--color-text-secondary);
  line-height: 1.5;
}

.sp-item-check {
  color: var(--color-success);
  flex-shrink: 0;
  margin-top: 2px;
}

.sp-contact {
  padding: 14px 18px;
}

.sp-contact-title {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 14px;
  font-weight: 600;
  color: var(--color-text);
}

.sp-contact-list {
  display: flex;
  flex-wrap: wrap;
  gap: 14px;
  margin-top: 10px;
}

.sp-contact-item {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  color: var(--color-text-secondary);
  font-family: var(--font-mono);
}

.sp-contact-empty {
  margin: 10px 0 0;
  font-size: 12px;
  color: var(--color-text-tertiary);
}

.sp-footnote {
  padding: 0 4px 12px;
}

.sp-footnote p {
  margin: 0;
  font-size: 11px;
  color: var(--color-text-tertiary);
  line-height: 1.7;
}
</style>
