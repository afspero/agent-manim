#!/usr/bin/env python3
"""Lightweight ManimCE geometry layout probe (L2 deterministic audit).

Wraps `manim` CLI execution during low-quality (-ql) renders, sampling visible
Mobject bounding boxes after each play/wait/tear_down step and writing a
compact JSON report (`layout_report.json`) for 0-token detection of:
  1. Safe-canvas out-of-bounds (default X: [-6.8, 6.8], Y: [-3.7, 3.7])
  2. Text / formula bounding-box overlaps
  3. Empty screen (no visible objects rendered)
"""

from __future__ import annotations

import json
import os
import shutil
import sys
from pathlib import Path
from typing import Any

SAFE_X = 6.8
SAFE_Y = 3.7
OVERLAP_MIN_RATIO = 0.05
OVERLAP_MIN_SPAN = 0.04

TEXT_CLASS_NAMES = {
    "Text",
    "MarkupText",
    "Paragraph",
    "Tex",
    "MathTex",
    "SingleStringMathTex",
    "Title",
    "DecimalNumber",
    "Integer",
}

BACKGROUND_CLASS_NAMES = {
    "NumberPlane",
    "FullScreenRectangle",
    "BackgroundRectangle",
}


def _class_names(mob: Any) -> set[str]:
    return {cls.__name__ for cls in type(mob).__mro__}


def _is_text_like(mob: Any) -> bool:
    return bool(_class_names(mob) & TEXT_CLASS_NAMES)


def _is_background_like(mob: Any) -> bool:
    return bool(_class_names(mob) & BACKGROUND_CLASS_NAMES)


def _is_visible(mob: Any) -> bool:
    try:
        if len(mob.points) > 0:
            fill_op = getattr(mob, "get_fill_opacity", lambda: 1.0)() or 0.0
            stroke_op = getattr(mob, "get_stroke_opacity", lambda: 1.0)() or 0.0
            if max(float(fill_op), float(stroke_op)) >= 0.05:
                return True
    except Exception:
        pass
    for sub in getattr(mob, "submobjects", []) or []:
        if _is_visible(sub):
            return True
    return False


def _bbox(mob: Any) -> tuple[float, float, float, float] | None:
    try:
        left = float(mob.get_left()[0])
        right = float(mob.get_right()[0])
        bottom = float(mob.get_bottom()[1])
        top = float(mob.get_top()[1])
        if right - left < 1e-4 and top - bottom < 1e-4:
            return None
        return (left, right, bottom, top)
    except Exception:
        return None


def _label(mob: Any) -> str:
    for attr in ("original_text", "text", "tex_string"):
        val = getattr(mob, attr, None)
        if isinstance(val, str) and val.strip():
            s = " ".join(val.strip().split())
            return s[:32] + ("..." if len(s) > 32 else "")
    return type(mob).__name__


def _collect_units(mobjects: list[Any]) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    """Return (all_checkable_units, text_units) without descending inside glyphs."""
    all_units: list[dict[str, Any]] = []
    text_units: list[dict[str, Any]] = []

    def walk(mob: Any) -> None:
        if mob is None or not _is_visible(mob):
            return
        if _is_text_like(mob):
            box = _bbox(mob)
            if box is not None:
                item = {
                    "type": type(mob).__name__,
                    "label": _label(mob),
                    "box": box,
                    "background": False,
                }
                all_units.append(item)
                text_units.append(item)
            return

        subs = getattr(mob, "submobjects", None) or []
        if subs and not _is_background_like(mob):
            # Descend into groups/containers so nested Text/Mobjects are inspected cleanly.
            has_child_units = False
            before = len(all_units)
            for sub in subs:
                walk(sub)
            if len(all_units) > before:
                has_child_units = True
            if has_child_units:
                return

        box = _bbox(mob)
        if box is not None:
            all_units.append(
                {
                    "type": type(mob).__name__,
                    "label": _label(mob),
                    "box": box,
                    "background": _is_background_like(mob),
                }
            )

    for top in mobjects:
        walk(top)
    return all_units, text_units


def _install_probe(report_path: str) -> dict[str, Any]:
    from manim import config as manim_config
    from manim.scene.scene import Scene

    state: dict[str, Any] = {
        "scene_ran": False,
        "scene_name": "",
        "safe_x": SAFE_X,
        "safe_y": SAFE_Y,
        "frame_width": round(float(getattr(manim_config, "frame_width", 14.222)), 3),
        "frame_height": round(float(getattr(manim_config, "frame_height", 8.0)), 3),
        "samples": 0,
        "non_empty_samples": 0,
        "max_visible_objects": 0,
        "out_of_bounds": [],
        "overlaps": [],
        "empty_screen": False,
        "_seen_oob": set(),
        "_seen_overlap": set(),
    }

    def sample(scene: Scene) -> None:
        state["scene_ran"] = True
        if not state["scene_name"]:
            state["scene_name"] = type(scene).__name__
        t = round(float(getattr(getattr(scene, "renderer", None), "time", 0.0) or 0.0), 2)

        all_units, text_units = _collect_units(list(getattr(scene, "mobjects", []) or []))
        state["samples"] += 1
        if all_units:
            state["non_empty_samples"] += 1
            if len(all_units) > state["max_visible_objects"]:
                state["max_visible_objects"] = len(all_units)

        # 1. Safe-zone out-of-bounds check
        for u in all_units:
            if u["background"]:
                continue
            x0, x1, y0, y1 = u["box"]
            edges: list[str] = []
            if x0 < -SAFE_X:
                edges.append("left")
            if x1 > SAFE_X:
                edges.append("right")
            if y0 < -SAFE_Y:
                edges.append("bottom")
            if y1 > SAFE_Y:
                edges.append("top")
            if edges:
                key = (u["type"], u["label"], tuple(edges))
                if key not in state["_seen_oob"]:
                    state["_seen_oob"].add(key)
                    state["out_of_bounds"].append(
                        {
                            "time": t,
                            "type": u["type"],
                            "label": u["label"],
                            "min_x": round(x0, 2),
                            "max_x": round(x1, 2),
                            "min_y": round(y0, 2),
                            "max_y": round(y1, 2),
                            "overflow_edges": edges,
                        }
                    )

        # 2. Text / formula pairwise bounding-box overlap check
        n = len(text_units)
        for i in range(n):
            a = text_units[i]
            ax0, ax1, ay0, ay1 = a["box"]
            area_a = max((ax1 - ax0) * (ay1 - ay0), 1e-9)
            for j in range(i + 1, n):
                b = text_units[j]
                bx0, bx1, by0, by1 = b["box"]
                ix0, ix1 = max(ax0, bx0), min(ax1, bx1)
                iy0, iy1 = max(ay0, by0), min(ay1, by1)
                iw, ih = ix1 - ix0, iy1 - iy0
                if iw <= OVERLAP_MIN_SPAN or ih <= OVERLAP_MIN_SPAN:
                    continue
                area_b = max((bx1 - bx0) * (by1 - by0), 1e-9)
                ratio = (iw * ih) / min(area_a, area_b)
                if ratio >= OVERLAP_MIN_RATIO:
                    pair_key = tuple(sorted([(a["type"], a["label"]), (b["type"], b["label"])]))
                    if pair_key not in state["_seen_overlap"]:
                        state["_seen_overlap"].add(pair_key)
                        state["overlaps"].append(
                            {
                                "time": t,
                                "first_type": a["type"],
                                "first_label": a["label"],
                                "second_type": b["type"],
                                "second_label": b["label"],
                                "overlap_ratio": round(ratio, 3),
                            }
                        )

    orig_play = Scene.play
    orig_wait = Scene.wait
    orig_tear_down = Scene.tear_down

    def wrapped_play(self: Scene, *args: Any, **kwargs: Any) -> Any:
        res = orig_play(self, *args, **kwargs)
        try:
            sample(self)
        except Exception:
            pass
        return res

    def wrapped_wait(self: Scene, *args: Any, **kwargs: Any) -> Any:
        res = orig_wait(self, *args, **kwargs)
        try:
            sample(self)
        except Exception:
            pass
        return res

    def wrapped_tear_down(self: Scene, *args: Any, **kwargs: Any) -> Any:
        try:
            sample(self)
        except Exception:
            pass
        return orig_tear_down(self, *args, **kwargs)

    Scene.play = wrapped_play  # type: ignore[assignment]
    Scene.wait = wrapped_wait  # type: ignore[assignment]
    Scene.tear_down = wrapped_tear_down  # type: ignore[assignment]
    state["_report_path"] = report_path
    return state


def _write_report(state: dict[str, Any]) -> None:
    report_path = state["_report_path"]
    payload = {
        "scene_name": state["scene_name"],
        "safe_x": state["safe_x"],
        "safe_y": state["safe_y"],
        "frame_width": state["frame_width"],
        "frame_height": state["frame_height"],
        "samples": state["samples"],
        "non_empty_samples": state["non_empty_samples"],
        "max_visible_objects": state["max_visible_objects"],
        "out_of_bounds": state["out_of_bounds"],
        "overlaps": state["overlaps"],
        "empty_screen": state["non_empty_samples"] == 0,
    }
    tmp_path = report_path + ".tmp"
    with open(tmp_path, "w", encoding="utf-8") as fh:
        json.dump(payload, fh, ensure_ascii=False, indent=2)
    os.replace(tmp_path, report_path)


def _export_final_mp4(media_dir: str, export_dir: str) -> None:
    videos_root = Path(media_dir) / "videos"
    if not videos_root.exists():
        return
    dst_root = Path(export_dir)
    dst_root.mkdir(parents=True, exist_ok=True)
    for mp4 in videos_root.rglob("*.mp4"):
        if "partial_movie_files" in mp4.parts:
            continue
        if mp4.stat().st_size == 0:
            continue
        shutil.copy2(mp4, dst_root / mp4.name)


def main() -> int:
    argv = sys.argv[1:]
    report_path = "/manim/layout_report.json"
    export_dir = ""

    if "--report" in argv:
        idx = argv.index("--report")
        if idx + 1 < len(argv):
            report_path = argv[idx + 1]
            argv = argv[:idx] + argv[idx + 2 :]
    if "--export-dir" in argv:
        idx = argv.index("--export-dir")
        if idx + 1 < len(argv):
            export_dir = argv[idx + 1]
            argv = argv[:idx] + argv[idx + 2 :]
    if "--" in argv:
        argv = argv[argv.index("--") + 1 :]

    media_dir = ""
    if "--media_dir" in argv:
        idx = argv.index("--media_dir")
        if idx + 1 < len(argv):
            media_dir = argv[idx + 1]

    state = _install_probe(report_path)

    from manim.__main__ import main as manim_main

    exit_code = 0
    try:
        manim_main(args=argv, standalone_mode=True)
    except SystemExit as exc:
        code = exc.code
        exit_code = code if isinstance(code, int) else (0 if code is None else 1)
    finally:
        if exit_code == 0 and state.get("scene_ran"):
            try:
                _write_report(state)
            except Exception as exc:
                sys.stderr.write(f"[manim_probe] failed to write report: {exc}\n")
        if exit_code == 0 and media_dir and export_dir:
            try:
                _export_final_mp4(media_dir, export_dir)
            except Exception as exc:
                sys.stderr.write(f"[manim_probe] failed to export mp4: {exc}\n")
    return exit_code


if __name__ == "__main__":
    sys.exit(main())
