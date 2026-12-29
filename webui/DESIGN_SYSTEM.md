# Observatory WebUI · Design System（@shadcn/ui 规范）

> 本文件是 WebUI 的视觉与组件契约。改页面之前先读这里；
> `src/components/ui/` 是唯一的组件体系，页面只组合、不重造。
>
> 规范基线：shadcn/ui 官方 [Theming](https://ui.shadcn.com/docs/theming)、
> [Components](https://ui.shadcn.com/docs/components/base/button) 与
> `shadcn` skill 的 styling / composition / forms / icons / base-vs-radix 规则。
> 项目差异仅在文末「Chromium 81 兼容」一节集中声明。

## 1. 项目配置

`webui/components.json`（`shadcn info` 的实际结果）：

| 字段 | 值 |
| --- | --- |
| `style` | `base-nova`（nova 视觉 + Base UI 基元，`base: "base"`） |
| `rsc` | `false`（Vite SPA） |
| `tailwind` | v4，`cssVariables: true`，`css: src/index.css`，`baseColor: neutral` |
| `iconLibrary` | `lucide` → `lucide-react` |
| `aliases` | `@/components`、`@/components/ui`、`@/lib/utils`、`@/lib`、`@/hooks` |
| `registries` | `@shadcn`（默认）、`@aceternity`（历史配置，非本设计体系） |

- 组件以源码形式落在 `src/components/ui/`，随仓库维护，不依赖运行时远程加载。
- 已移除：`@radix-ui/themes`、除 `@base-ui/react` 外的其它 UI 库、Aceternity 装饰组件、
  `framer-motion`、`recharts`（未使用）及其 CSS。
- 组件骨架来自官方 registry（`https://ui.shadcn.com/r/styles/base-nova/*`），
  本地只做两类受控改动：① 语义令牌映射到本项目色值；② Chromium 81 兼容替换（§9）。
- Tailwind 已通过 `@source not "../DESIGN_SYSTEM.md"` 将本文档排除出源码扫描，
  文档中的类名示例不会被误编译进产物。

## 2. 主题与令牌（Theming）

遵循 @shadcn 的 **CSS 变量 → `@theme inline` → Tailwind 工具类 → 组件** 链路：

1. `:root` 与 `.dark` 定义语义变量，命名遵循 `name` / `name-foreground` 配对
   （`primary` 配 `primary-foreground`，背景色省略 `-background` 后缀）。
2. `@theme inline` 把变量注册为 `--color-*`，从而得到 `bg-primary`、`text-muted-foreground`、
   `border-border`、`ring-ring` 等工具类。
3. 所有颜色、圆角、字体集中在 `src/index.css`；**不得新建第二个 CSS 文件定义令牌，页面不得硬编码色值**。

官方令牌职责与本项目映射：

| 令牌 | 官方用途 | 本项目取值要点 |
| --- | --- | --- |
| `background` / `foreground` | 页面底色、默认文字 | `#f7f7f8` / `#09090b`（暗色 `#09090b` / `#fafafa`） |
| `card` / `card-foreground` | 面板、仪表盘卡片 | `#ffffff` / `foreground` |
| `popover` / `popover-foreground` | 弹层、下拉、Sheet | `#ffffff` |
| `primary` / `primary-foreground` | 主操作、选中态、高强调 | 墨色 `#18181b` / `#fafafa`（非品牌蓝） |
| `secondary` / `secondary-foreground` | 次操作、辅助表面 | `#f4f4f5` |
| `muted` / `muted-foreground` | 次级表面、描述、占位、提示 | `#f4f4f5` / `#616167` |
| `accent` / `accent-foreground` | hover、focus、菜单高亮 | `#f4f4f5` |
| `destructive` / `destructive-foreground` | 危险操作、错误强调 | `#b91c1c` / `#ffffff` |
| `border` / `input` / `ring` | 边框、表单控件边框、焦点环 | `#e4e4e7`；`ring` 指向主色 |
| `chart-1..5` | 图表配色 | 中性灰阶 + 状态色 |
| `radius` | 圆角标度基准 | `0.5rem`；`--radius-sm/md/lg/xl` 由此派生 |

**项目扩展令牌**（@shadcn 官方仅提供 `destructive` 一种状态色，设备状态需要四态，
且 Chromium 81 无法计算 `color-mix()`，故一律用**不透明**色值）：

- `faint`：三级文字（时间戳、禁用、提示）。
- `success` / `success-foreground` / `success-soft`：在线、成功。
- `warning` / `warning-foreground` / `warning-soft`：受限、超时、待处理。
- `destructive-soft` / `destructive-hover`、`primary-soft` / `primary-hover`、`border-soft` / `border-strong`、
  `selected`、`shadow-pop`：不透明替代透明度后缀与玻璃效果。

> **禁止 `bg-x/10` 这类透明度工具类**（依赖 `color-mix()`，Chromium 81 会丢弃）；
> 需要浅色底时一律使用 `*-soft` 令牌。禁止 `oklch()`、`color-mix()`、`@property`。
> 扩展新令牌时按官方配方：在 `:root` 与 `.dark` 中定义，再在 `@theme inline` 中暴露 `--color-*`。

## 3. 样式规则（Styling）

@shadcn 强制规则，页面与业务组件一律遵守：

| 规则 | 错误 | 正确 |
| --- | --- | --- |
| 语义色，不用原始色值 | `bg-blue-500 text-white`、`text-emerald-600` | `bg-primary text-primary-foreground`、`Badge variant="success"` |
| 优先内置变体 | `<Button className="border border-input bg-transparent hover:bg-accent">` | `<Button variant="outline">` |
| `className` 只管布局 | `<Card className="bg-blue-100 font-bold">` | `<Card className="max-w-md mx-auto">` |
| 不用 `space-x-*` / `space-y-*` | `space-y-4` | `flex flex-col gap-4` |
| 等宽高用 `size-*` | `w-10 h-10` | `size-10` |
| 截断用 `truncate` | `overflow-hidden text-ellipsis whitespace-nowrap` | `truncate` |
| 不手写 `dark:` 覆盖 | `bg-white dark:bg-zinc-950` | `bg-background` |
| 条件类名用 `cn()` | ``className={`flex ${active ? "..." : "..."}`}`` | `className={cn("flex", active && "...")}` |
| 不给浮层手写 `z-index` | `z-50` / `z-[999]` | 由 Dialog / Sheet / Popover 自行管理层级 |
| 加载与滚动渐隐用内置工具类 | 自定义 `@keyframes`、`bg-clip-text` 扫光 | `shimmer`、`scroll-fade` / `scroll-fade-x` / `scroll-fade-b` |

`className` 自定义外观的顺序：**内置变体 → 语义令牌 → CSS 变量 → 修改组件源码加 cva 变体**。
不为单个页面增加一次性样式；变体不足时加有语义的变体（如 `success`、`warning`）。

## 4. 组件组合（Composition）

### 4.1 基础组合规则

- **Item 必须在 Group 内**：`SelectItem` → `SelectGroup`；`DropdownMenuItem` → `DropdownMenuGroup`；
  `CommandItem` → `CommandGroup`；`TabsTrigger` → `TabsList`。
- **浮层选择**：
  | 场景 | 组件 |
  | --- | --- |
  | 需要输入的聚焦任务 | `Dialog` |
  | 危险操作确认 | `AlertDialog`（本项目统一封装为 `ConfirmDialog`） |
  | 侧边详情 / 筛选面板 | `Sheet` |
  | 移动端底部面板 | `Drawer` |
  | 悬停速览 | `HoverCard` |
  | 点击上下文小内容 | `Popover` |
- `Dialog` / `Sheet` / `AlertDialog` **必须有 Title**（可 `className="sr-only"` 视觉隐藏）。
- **完整 Card 结构**，不把内容全塞进 `CardContent`：
  ```
  Card
  ├── CardHeader（CardTitle / CardDescription / CardAction）
  ├── CardContent
  └── CardFooter
  ```
  官方还提供 `size="sm"` 与 `--card-spacing` 控制间距。
- **不用自定义 markup 代替现成组件**：提示用 `Alert`；空状态用 `Empty`；
  分隔用 `Separator`（不用 `<hr>` / `border-t` div）；加载占位用 `Skeleton`（不用 `animate-pulse` div）；
  状态标签用 `Badge`（不用手写彩色 span）。
- **Button 没有 `isPending` / `isLoading`**：用 `Spinner` + `data-icon="inline-start"` + `disabled` 组合。
- **Avatar 必须有 `AvatarFallback`**。

### 4.2 Base UI 与 Radix 的 API 差异

本项目 `base: "base"`（Base UI 基元），**不要套用 Radix 写法**：

| 场景 | Base UI（本项目） | Radix（勿用） |
| --- | --- | --- |
| 替换渲染元素 | `render={<Button />}`；非 button 元素另加 `nativeButton={false}` | `asChild` |
| Select 选项 | 根组件必须传 `items`；占位用 `{ label: "…", value: null }` | `<SelectValue placeholder="…" />` |
| Select 定位 | `alignItemWithTrigger={false}` | `position="popper"` |
| ToggleGroup 单选 | `defaultValue={["daily"]}`（数组）；多选 `multiple` | `type="single"` / `type="multiple"` |
| Slider 单值 | `defaultValue={50}`（数字） | `defaultValue={[50]}` |
| Accordion | `defaultValue={["item-1"]}`；多选 `multiple` | `type="single" collapsible defaultValue="item-1"` |

### 4.3 表单（Forms）

- 表单布局用 `FieldGroup` + `Field`，不用裸 `div` + `space-y-*`；设置页用 `Field orientation="horizontal"`；
  视觉隐藏标签用 `FieldLabel className="sr-only"`。
- 相关复选/单选/开关用 `FieldSet` + `FieldLegend` 分组，不用标题 div。
- 控件选择：`Input` / `Textarea` / `Select` / `Switch`（设置）或 `Checkbox`（表单） /
  `RadioGroup` / `2–7` 项切换用 `ToggleGroup` + `ToggleGroupItem`（不要循环 Button 手搓选中态）。
- 输入框内嵌按钮用 `InputGroup` + `InputGroupInput` + `InputGroupAddon`；
  **禁止**在 `InputGroup` 里放裸 `Input`/`Textarea`，也禁止 `relative` + 绝对定位按钮贴输入框。
- 校验与禁用必须成对：`<Field data-invalid>` + `<Input aria-invalid />`；
  `<Field data-disabled>` + `<Input disabled />`。

### 4.4 图标（Icons）

- 统一从 `lucide-react` 导入（与 `iconLibrary: "lucide"` 一致）。
- `Button` 内图标加 `data-icon="inline-start"` / `data-icon="inline-end"`，**不加 `size-4` 等尺寸类**
  （由组件 CSS 管理）；`DropdownMenuItem`、`Alert`、`Sidebar*` 内同理。
- 图标作为组件对象传递（`icon={CheckIcon}`），不用字符串键查表。

### 4.5 通知（Toast）

本项目为 Base UI 体系，使用 `src/components/ui/toast.tsx` 导出的 `toast`：

```tsx
import { toast } from "@/components/ui/toast"

toast.add({ title: "已保存。" })
```

不要用 `sonner` 的 `toast.success()` 写法（那是 Radix / React Aria 项目的约定）。

## 5. 组件清单

基元（`src/components/ui/`，25 个，基于 base-nova 在本地维护）：

`alert` `alert-dialog` `badge` `breadcrumb` `button` `card` `dialog`
`dropdown-menu` `empty` `field` `input` `label` `progress` `select`
`separator` `sheet` `skeleton` `spinner` `switch` `table` `tabs`
`textarea` `toast` `toggle-group` `tooltip`

业务组合（`src/components/`）：

`app-shell`（侧栏 / 底部 dock / 更多面板）
`page-header`（标题 + 工具栏 + 操作区，可选描述，`MetaChip` 映射 Badge 变体）
`panel`（**Card 之上的唯一内容容器**：无外边框、`rounded-xl`、`shadow-sm`；
头部与内容共用 `content-inset`，可选 `flush` 列表模式；`PanelRow` 是固定 80px 键列）
`section`（`panel` 的兼容包装，legacy 页面仍可用）
`stat-card`（`StatStrip` / `StatCell` 指标条，`StatCard` 单卡）
`device-card`（设备卡）
`status-badge`（唯一的在线状态渲染）
`meter` / `ring-meter`（Progress 与 SVG 仪表）
`async-state`（Banner / ErrorBlock / EmptyBlock / LoadingBlock / Pager）
`confirm-dialog` `frame-view` `error-boundary` `live-bridge`
`dss-audio-control` `dss-campus-2d` `dss-campus-3d` `dss-record-panel`

规则：

- 页面只组合这些组件；不要新增第二套按钮/卡片/表格。
- 危险操作一律走 `ConfirmDialog`，并在异步操作完成后再关闭。
- 所有状态色只表达状态，不用于装饰。

## 6. 可视度、对比度与明暗模式

### 6.1 对比度基线（WCAG 2.1）

按 WCAG 相对亮度公式对当前令牌实测（正文 AA ≥ 4.5:1，大字 / 非文本 UI ≥ 3:1）：

| 配对 | 浅色 | 深色 | 判定 |
| --- | --- | --- | --- |
| `foreground` / `background` | 18.58:1 | 19.06:1 | AAA |
| `foreground` / `card` | 19.90:1 | 18.59:1 | AAA |
| `primary-foreground` / `primary` | 16.97:1 | 16.97:1 | AAA |
| `muted-foreground` / `background` | 5.75:1 | 10.52:1 | AA / AAA |
| `muted-foreground` / `card` | 6.15:1 | 10.26:1 | AA / AAA |
| `faint` / `background` | 5.17:1 | 7.76:1 | AA / AAA |
| `faint` / `card` | 5.54:1 | 7.57:1 | AA / AAA |
| `success` / `success-soft` | 6.53:1 | 9.09:1 | AA / AAA |
| `warning` / `warning-soft` | 6.36:1 | 8.54:1 | AA / AAA |
| `destructive` / `destructive-soft` | 5.91:1 | 6.24:1 | AA |
| `border` / `card`（表面边界） | 1.27:1 | 1.48:1 | 仅作装饰分隔，不能单独表示可交互状态 |

**可视度规则**：

- 正文、表单值、表格数据、导航项一律 `foreground` 或 `muted-foreground`，**禁止用 `faint` 承载需要阅读的信息**；
  `faint` 只用于装饰性分隔符、已禁用控件的视觉弱化，以及带 `title` 的辅助时间戳。
- 更新令牌时同时复测浅色和深色的文字对比度。通过对比度检查不代表可以用淡色代替正文层级。
- 表面层次不能只靠 1px 边框：`#f7f7f8` 与 `#ffffff` 的对比仅 1.07:1，
  `#09090b` 与 `#0d0d10` 仅 1.03:1，靠 `shadow-sm` 与 `shadow-pop` 区分 Z 轴。
- 状态语义必须**双编码**（色点/徽标 + 文字标签），不可仅靠颜色区分在线/受限/离线；
  状态色仅用于状态，不用于装饰。`StatusBadge` 是唯一的状态渲染入口。
  - 焦点可见性：`:focus-visible` 2px 主色轮廓；Chromium 81 以 `:focus` 兜底（§9）。
- 动效：只动画 `transform`/`opacity`，`prefers-reduced-motion` 下关闭。

### 6.2 明暗模式

- **机制**：shadcn/ui 无运行时 ThemeProvider；唯一开关是 `<html class="dark">` + CSS 变量覆盖，
  并同步 `html.style.colorScheme`（原生滚动条、表单控件跟随）。
- **模式**：`ThemeMode = "system" | "light" | "dark"`，默认 `system`，持久化键 `observatory.theme`。
- **首屏**：`index.html` 的内联脚本在首次绘制前读 `localStorage` / `prefers-color-scheme` 并打上
  `html.dark`，避免深色用户的白屏闪烁；`src/lib/theme.ts` 在模块加载时 `applyTheme(currentMode)` 对齐。
- **单一数据源**：`theme.ts` 用模块级 store + `useSyncExternalStore` 同步所有消费者
  （顶栏循环按钮、移动端「更多」Sheet、登录页切换器），系统偏好监听只注册一次。
- **切换入口**：顶栏循环 `system → light → dark → system`；「更多」Sheet 提供三选一显式选择。
- **设计约束**：
  - 页面/组件一律用语义令牌，不写 `dark:` 覆盖；令牌在 `:root` 与 `.dark` 成对定义，
    新增令牌必须同时给出明暗两套值。
  - 深色不是简单反色：面板 `#0d0d10`、弹层 `#141418`、hover `#27272a` 逐级提亮，
    状态色用高亮色（`success #8ecead`、`warning #e1b47d`、`destructive #f87171`）配深色软底。
  - 暗色下原生日期/时间选择器图标用 `filter: invert(0.8)` 保证可见。
  - `:root` 中 `--c-bg` 等原始变量与 `@theme inline` 的 `--color-*` 映射分离，
    换肤只改变量层，不改组件类。

## 7. 布局与节奏

- 桌面：240px 侧栏；AppShell 主内容最大 1440px，`px-6 py-5 xl:px-8 xl:py-6`。
  监控工作区例外：使用剩余宽高与 `p-4`，视频完整缩放，不裁切。移动端保留顶部栏与底部 dock；手表用文档滚动。
- 页头将标题、视图切换和主要操作放在同一行，空间不足时工具栏自然换行。长列表按需筛选，避免常驻搜索和重复计数。
- 主任务优先在一个视口内完成，内容少时面板自然高度。录像回放替换桌面列表，退出后还原列表位置；
  新建录制先选择机位，再在同一步设置参数、核对并提交。手机与手表顺序阅读，不固定长表单高度。
- `Card` 默认 `rounded-2xl`；`Panel` 统一 `rounded-xl`、`shadow-sm`。面板间距 16px；
  头部 `pt-4 pb-3`，有标题时内容 `pt-1 pb-4`，无标题时 `py-4`。`flush` 列表行与标题共用
  `.content-inset`（手表 12px、手机 16px、640px 起 24px），行分隔线用 `border`。
- 字号（14px 基准）：
  - 页头 `text-lg`（18px）`font-semibold`；面板标题 `text-base`（16px）。
  - 正文、表单值、表格与导航项 `text-sm`（14px）；触屏输入框 16px，避免输入时自动缩放。
  - 辅助信息 `text-xs`（13px），用 `muted-foreground`。数字使用 `.tnum`，避免同一指标重复图文展示。
- `--control-height` 在桌面精确指针下为 36px，其余为 44px；`Switch` 通过扩展点击区而非增高轨道适配触控。
- 侧栏：Logo 区 `px-4 py-5`；分组标题 `px-2 py-2 text-xs font-semibold`；
  菜单项 `px-2 py-2`、图标 `size-4 stroke-[1.5]`；选中项 `bg-secondary` + 左侧 4px 黑条；
  状态与版本在底部第一行，图标操作在第二行。
- Tabs（line）：左对齐撑满容器，2px 圆角下划线（`rounded-full`），
  选中态切换用 200ms opacity 过渡。
- 数字一律 `.tnum`（等宽数字）；触控目标不小于 44px（`.tap` / `pointer: coarse` 规则）。

## 8. @shadcn CLI 工作流

所有组件命令在 `webui/` 下运行，使用项目包管理器 `pnpm`：

```bash
pnpm dlx shadcn@latest info --json          # 项目配置与已安装组件
pnpm dlx shadcn@latest docs <component>     # 官方用法与示例链接
pnpm dlx shadcn@latest search -q "..."      # 搜索注册表
pnpm dlx shadcn@latest view @shadcn/<name>  # 查看未安装组件详情
pnpm dlx shadcn@latest add <name>           # 添加组件
pnpm dlx shadcn@latest add <name> --dry-run # 预览影响文件
pnpm dlx shadcn@latest add <name> --diff <file>  # 对比上游与本地差异
```

- 更新已有组件时先 `--dry-run` + `--diff`，保留本地兼容改动；
  **未经明确批准不使用 `--overwrite`**，也不手动从 GitHub 拉取原始文件。
- 添加组件后按官方 audit checklist 复核：命名/默认导入、依赖安装、TypeScript 错误、
  组合结构（Item 在 Group 内、浮层有 Title）、图标库与样式规则。

## 9. Chromium 81（手表 WebView）兼容

**兼容链路必须保留**，除非有实测证据证明可以删除。这是对 @shadcn 默认产物（依赖
OKLCH、`@layer`、`:has()`、容器查询、独立 `translate` 属性）的受控偏离：

1. `vite-plugin-legacy-js.ts`：构建后 Babel 降到 chrome 81（私有方法、逻辑赋值等），
   不使用 esbuild 降级（会破坏 Base UI 菜单）。
2. `vite-plugin-legacy-css.ts`：为不支持 `@layer` 的引擎生成扁平 stylesheet，并在其中：
   - 展开 `@layer`；
   - 把 `padding-inline/block`、`margin-inline/block`、`inset-inline/block` 等逻辑属性
     改为物理属性（Chromium 81 只有 `-start/end` 长写，没有简写）；
   - 为 flex `gap` 生成 margin 回退。
3. `src/compat.ts`：仅在缺少时补齐 `Object.hasOwn`、`structuredClone`、
   `Array.prototype.at`、`MediaQueryList.addEventListener`。
4. 现代 CSS 使用约束：
   - 颜色：只用不透明令牌；不用 `color-mix()`、`oklch()`、透明度后缀。
   - 位移/旋转/缩放：不用 `translate-*` / `rotate-*` / `scale-*` 工具类
     （编译成独立的 `translate`/`rotate`/`scale` 属性，Chromium 104）；
     改用 `transform`（见 `.ui-dialog`、`.switch-thumb`、`.sheet-panel-*`）。
   - 选择器：不依赖 `:has()`（Chromium 105）实现功能；不依赖容器查询。
   - 尺寸：不用 `aspect-ratio` 工具类，改用 `.ratio-*`（带 padding 回退）；
     不用 `100dvh`，改用 `.app-vh`（带 `@supports` 回退）。
   - 动画：只动画 `transform`/`opacity`，`prefers-reduced-motion` 下关闭。
   - 焦点：Chromium 81 无 `:focus-visible`，`src/index.css` 以 `:focus` 兜底键盘轮廓。

`scripts/check-legacy-artifacts.mjs` 会对 `dist/` 做产物级检查，构建后运行。

## 10. 自检

```bash
pnpm typecheck   # tsc -b --noEmit
pnpm build       # tsc -b && vite build（含 compat 产物）
pnpm check:legacy  # 等价于 node scripts/check-legacy-artifacts.mjs
```
