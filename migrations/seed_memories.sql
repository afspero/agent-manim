-- =============================================================================
-- agent-manim 冷启动长期记忆语料（seed_memories.sql）
-- 作用：
--   为 evolution_memories 表预置 18 条 ManimCE v0.22 实战语料：
--     - 12 条 ANTI_PATTERN（高频报错、废弃 API、中文字体、画布防重叠避坑规则）
--     -  6 条 SKILL（经验证的高频科普动画代码骨架模板）
-- 特点：
--   1. 使用 ON CONFLICT (mem_type, title) DO NOTHING，支持幂等重复执行
--   2. content_tsv 列会由 PostgreSQL 生成列自动分词并写入 GIN 索引
--   3. embedding 列初始为 NULL，后续在 S10 接入 Embedding 客户端后批量补全向量
-- =============================================================================

BEGIN;

INSERT INTO evolution_memories (mem_type, title, content, score, is_active)
VALUES
-- =============================================================================
-- 一、ANTI_PATTERN（12 条高频避坑规则）
-- =============================================================================
(
    'ANTI_PATTERN',
    '中文字体设置与 MathTex 禁用 font 参数',
    '【触发条件】渲染包含中文的标题、标签或说明文字时。
【错误现象】Text 不指定中文字体导致方块乱码；或给 MathTex/Tex 传入 font="Noto Sans CJK SC" 触发 TypeError: MathTex.__init__() got an unexpected keyword argument ''font''。
【正确写法】凡是包含中文的 Text 必须显式传 font="Noto Sans CJK SC"（例如 Text("快速排序", font="Noto Sans CJK SC", font_size=40)）；MathTex 与 Tex 绝对不要传 font 参数，只用于纯 LaTeX 数学公式。',
    0.75,
    TRUE
),
(
    'ANTI_PATTERN',
    '禁止在 MathTex 中直接混排中文',
    '【触发条件】需要在同一行同时展示中文说明和数学公式（如“时间复杂度：O(n log n)”）时。
【错误现象】在 MathTex(r"时间复杂度: O(n \log n)") 中直接写中文会导致 pdflatex 编译报错退出。
【正确写法】拆分为 Text("时间复杂度：", font="Noto Sans CJK SC", font_size=32) 与 MathTex(r"O(n \log n)", font_size=36)，再用 VGroup(label, formula).arrange(RIGHT, buff=0.2) 水平组合对齐。',
    0.75,
    TRUE
),
(
    'ANTI_PATTERN',
    'ManimCE 废弃旧版 ManimGL 动画与文本类 API',
    '【触发条件】生成 ManimCE v0.22 代码时模型受老版 3Blue1Brown (manimlib) 语料影响。
【错误现象】NameError: name ''ShowCreation'' / ''TextMobject'' / ''TexMobject'' / ''FadeOutAndShift'' / ''CircleIndicate'' is not defined。
【正确写法】严格使用 ManimCE 替代 API：ShowCreation -> Create；TextMobject -> Text；TexMobject -> MathTex；FadeOutAndShift(m, DOWN) -> FadeOut(m, shift=DOWN)；CircleIndicate -> Circumscribe 或 Indicate。',
    0.75,
    TRUE
),
(
    'ANTI_PATTERN',
    'ManimCE 坐标系禁止继承 GraphScene 或调用 get_graph',
    '【触发条件】绘制函数图像、坐标轴、微积分或线性代数曲线时。
【错误现象】NameError: name ''GraphScene'' is not defined 或 AttributeError: ''Axes'' object has no attribute ''get_graph''。
【正确写法】继承 Scene，直接实例化 axes = Axes(x_range=[-4, 4, 1], y_range=[-3, 3, 1], x_length=8, y_length=5)，使用 curve = axes.plot(lambda x: x**2, color=YELLOW) 绘制曲线，用 axes.get_graph_label(curve, label=MathTex("y=x^2")) 加标签。',
    0.75,
    TRUE
),
(
    'ANTI_PATTERN',
    '画布安全边界约束防止内容溢出画面',
    '【触发条件】长文本、多列数组、复杂公式或大图放入默认画布（宽 14.2，高 8.0，x∈[-7.1, 7.1]，y∈[-4, 4]）时。
【错误现象】文字左右被裁切出框，或底部字幕掉出屏幕外。
【正确写法】顶部标题统一使用 .to_edge(UP, buff=0.45)，底部解说用 .to_edge(DOWN, buff=0.45)；任意宽元素（文字、公式组、数组 VGroup）展示前必须做宽度保护：if group.width > 12.2: group.scale_to_fit_width(12.2)，高度保护：if group.height > 6.2: group.scale_to_fit_height(6.2)。',
    0.75,
    TRUE
),
(
    'ANTI_PATTERN',
    '严禁元素重叠与不退场直接叠加新内容',
    '【触发条件】同一分镜包含多个连续讲解步骤、步骤说明文字切换或公式推导时。
【错误现象】新旧文字叠在同一坐标形成重影，或标签压在图形上无法阅读。
【正确写法】相对定位优先使用 .next_to(target, DOWN, buff=0.35) 与 VGroup(...).arrange(DOWN, buff=0.35)；更新说明文字时必须使用 ReplacementTransform(old_text, new_text) 或先 FadeOut(old_group) 再展示新内容，切勿直接把新 Text 叠在旧 Text 上。',
    0.75,
    TRUE
),
(
    'ANTI_PATTERN',
    '固定入口类名 MainScene 与单文件可执行规范',
    '【触发条件】每次输出完整的 Manim Python 代码文件时。
【错误现象】沙箱执行 manim -ql scene.py MainScene 时报错 MainScene not in scene.py。
【正确写法】必须以 from manim import * 开头，且主动画类名严格命名为 class MainScene(Scene):，所有动画逻辑写在 def construct(self): 内，不要依赖自定义命令行参数或外部模块导入。',
    0.75,
    TRUE
),
(
    'ANTI_PATTERN',
    '无网沙箱严禁引用外部图片 SVG 或系统调用',
    '【触发条件】试图展示图标、背景图或调用系统命令时。
【错误现象】FileNotFoundError（沙箱只有 scene.py，无外部图片文件），或触发静态安全预检拦截（os.system / subprocess / socket / urllib）。
【正确写法】禁止使用 ImageMobject、SVGMobject 外部文件路径及任何网络/文件系统模块；所有示意图必须用 Manim 原生矢量图元（Rectangle、RoundedRectangle、Circle、Arrow、Line、Polygon、Dot）纯代码绘制。',
    0.75,
    TRUE
),
(
    'ANTI_PATTERN',
    '颜色常量仅使用 ManimCE 内置值或 Hex 字符串',
    '【触发条件】为不同节点、高亮状态指定配色时。
【错误现象】NameError: name ''LIGHT_BLUE'' / ''DARK_YELLOW'' / ''CYAN'' / ''SKY_BLUE'' is not defined。
【正确写法】仅使用常见内置颜色常量（BLUE, BLUE_B, BLUE_D, YELLOW, GREEN, GREEN_B, RED, RED_B, ORANGE, TEAL, PURPLE, WHITE, GRAY, GOLD）或直接传标准十六进制色值字符串（如 color="#38BDF8"）。',
    0.75,
    TRUE
),
(
    'ANTI_PATTERN',
    'Transform 与 ReplacementTransform 避免幽灵重影',
    '【触发条件】对同一个变量连续执行多步公式变形（eq1 -> eq2 -> eq3）时。
【错误现象】使用 Transform(eq1, eq2) 后再执行 Transform(eq2, eq3) 或 FadeOut(eq2)，导致画面残留 eq1 无法清除。
【正确写法】连续替换场景中的对象时统一使用 ReplacementTransform(eq1, eq2)，此时 eq1 自动从场景移除、eq2 成为当前在场对象，后续直接对 eq2 操作即可。',
    0.70,
    TRUE
),
(
    'ANTI_PATTERN',
    '使用 add_updater 后必须在退场前清理 Updater',
    '【触发条件】使用 always_redraw 或 add_updater 让标签跟随动点、箭头跟随柱状块移动时。
【错误现象】被跟随对象 FadeOut 或 Transform 后，updater 持续触发导致位置跳变或异常报错。
【正确写法】在切换阶段、Transform 或 FadeOut 前，对绑定过 updater 的对象调用 obj.clear_updaters()，然后再执行退场动画。',
    0.70,
    TRUE
),
(
    'ANTI_PATTERN',
    '结尾必须留白定格防止抽帧抓到空白过渡',
    '【触发条件】每个分镜 construct(self) 函数执行完毕前。
【错误现象】视频最后一帧刚播完动画就立刻截断，观看突兀，且 FFmpeg 末尾抽帧可能抓到未完成状态。
【正确写法】每个关键步骤结束后至少 self.wait(0.6)，整个分镜最终定格画面必须调用 self.wait(1.5) 保证视觉稳定。',
    0.70,
    TRUE
),

-- =============================================================================
-- 二、SKILL（6 条可复用 ManimCE 动画代码模板）
-- =============================================================================
(
    'SKILL',
    '顶部中文标题栏与底部字幕安全分区布局模板',
    '【适用场景】所有科普分镜的标准开场与分区排版，确保顶部标题、中间主动画区、底部中文解说互不遮挡。
【核心代码骨架】
```python
title = Text("分镜标题", font="Noto Sans CJK SC", font_size=38, color=BLUE_B).to_edge(UP, buff=0.4)
underline = Line(LEFT * 5.5, RIGHT * 5.5, color=BLUE_D, stroke_width=2).next_to(title, DOWN, buff=0.15)
caption = Text("底部简洁说明文字", font="Noto Sans CJK SC", font_size=26, color=GRAY_A).to_edge(DOWN, buff=0.4)
if caption.width > 12.2:
    caption.scale_to_fit_width(12.2)
self.play(Write(title), Create(underline))
# 中间主动画区保持在 y ∈ [-2.2, 2.2] 之间，绝不侵入标题与底部字幕区
self.play(FadeIn(caption, shift=UP * 0.2))
```',
    0.75,
    TRUE
),
(
    'SKILL',
    '数组柱状图高亮与弧线交换动画模板',
    '【适用场景】冒泡排序、快速排序、选择排序、插入排序等数组可视化与元素交换。
【核心代码骨架】
```python
values = [5, 2, 8, 3, 6]
bars = VGroup()
for v in values:
    rect = RoundedRectangle(width=1.0, height=v * 0.42, corner_radius=0.08, fill_color=BLUE_D, fill_opacity=0.85, stroke_color=WHITE)
    num = Text(str(v), font="Noto Sans CJK SC", font_size=26).move_to(rect.get_center())
    bars.add(VGroup(rect, num))
bars.arrange(RIGHT, buff=0.35, aligned_edge=DOWN).move_to(ORIGIN)

# 高亮第 i 和 j 个元素并弧线交换位置
i, j = 0, 1
self.play(bars[i][0].animate.set_fill(ORANGE, 0.95), bars[j][0].animate.set_fill(ORANGE, 0.95))
pos_i, pos_j = bars[i].get_center().copy(), bars[j].get_center().copy()
self.play(
    bars[i].animate.move_to(pos_j),
    bars[j].animate.move_to(pos_i),
    path_arc=PI / 2,
    run_time=0.8,
)
bars.submobjects[i], bars.submobjects[j] = bars.submobjects[j], bars.submobjects[i]
self.play(bars[i][0].animate.set_fill(BLUE_D, 0.85), bars[j][0].animate.set_fill(BLUE_D, 0.85))
```',
    0.75,
    TRUE
),
(
    'SKILL',
    '双指针箭头指示器与平滑移动模板',
    '【适用场景】二分查找、滑动窗口、快慢指针、数组遍历高亮。
【核心代码骨架】
```python
def make_pointer(label_text, target_mob, direction=DOWN, color=YELLOW):
    arrow = Arrow(start=direction * 0.9, end=ORIGIN, color=color, buff=0.05, stroke_width=4)
    lbl = Text(label_text, font="Noto Sans CJK SC", font_size=24, color=color)
    lbl.next_to(arrow, direction, buff=0.1)
    ptr = VGroup(arrow, lbl)
    ptr.next_to(target_mob, direction, buff=0.15)
    return ptr

# 移动指针到新索引 target_new：
# self.play(ptr.animate.next_to(cells[mid], DOWN, buff=0.15), run_time=0.6)
```',
    0.75,
    TRUE
),
(
    'SKILL',
    '中文标签与 MathTex 公式混排及重点框选模板',
    '【适用场景】数学定理、物理公式、算法复杂度与注意力机制公式展示。
【核心代码骨架】
```python
label = Text("欧拉恒等式：", font="Noto Sans CJK SC", font_size=32, color=WHITE)
formula = MathTex(r"e^{i\pi} + 1 = 0", font_size=46, color=YELLOW)
row = VGroup(label, formula).arrange(RIGHT, buff=0.25).move_to(ORIGIN)
if row.width > 12.2:
    row.scale_to_fit_width(12.2)
box = SurroundingRectangle(formula, color=TEAL, buff=0.18, corner_radius=0.1)
self.play(Write(label), Write(formula))
self.play(Create(box))
```',
    0.75,
    TRUE
),
(
    'SKILL',
    'Axes 坐标系与动态曲线动点演示模板',
    '【适用场景】函数图像、梯度下降、导数切线、概率分布可视化。
【核心代码骨架】
```python
axes = Axes(
    x_range=[-3, 3, 1], y_range=[0, 10, 2],
    x_length=8.0, y_length=4.6,
    axis_config={"include_numbers": True, "font_size": 22},
).move_to(DOWN * 0.2)
curve = axes.plot(lambda x: x**2, x_range=[-2.8, 2.8], color=BLUE_B)
tracker = ValueTracker(-2.5)
dot = always_redraw(lambda: Dot(axes.c2p(tracker.get_value(), tracker.get_value() ** 2), color=YELLOW, radius=0.1))
self.play(Create(axes), Create(curve))
self.add(dot)
self.play(tracker.animate.set_value(0.0), run_time=2.0)
dot.clear_updaters()
```',
    0.75,
    TRUE
),
(
    'SKILL',
    '树与链表圆形节点及防穿模箭头连线模板',
    '【适用场景】链表反转、二叉树遍历、红黑树、图论 Dijkstra 最短路节点连线。
【核心代码骨架】
```python
def make_node(val, pos, color=BLUE_D):
    circle = Circle(radius=0.42, fill_color=color, fill_opacity=0.85, stroke_color=WHITE, stroke_width=2.5)
    txt = Text(str(val), font="Noto Sans CJK SC", font_size=26).move_to(circle.get_center())
    return VGroup(circle, txt).move_to(pos)

def connect_nodes(src, dst, color=GRAY_A):
    # 使用单位方向向量从圆边出发与到达，避免箭头穿入圆心压住数字
    v = dst.get_center() - src.get_center()
    unit = v / np.linalg.norm(v)
    r = src[0].radius
    return Arrow(src.get_center() + unit * r, dst.get_center() - unit * r, buff=0.05, color=color, stroke_width=3)
```',
    0.75,
    TRUE
)
ON CONFLICT (mem_type, title) DO NOTHING;

COMMIT;
