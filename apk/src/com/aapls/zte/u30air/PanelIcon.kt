package com.aapls.zte.u30air

import android.content.Context
import android.graphics.Canvas
import android.graphics.Paint
import android.graphics.Path
import android.view.View

internal enum class Glyph { REFRESH, CPU, GLOBE, COPY, PORT, LOCK, SHIELD, NEXT, OPEN }

/** Small, density-independent line icons matching the Web console's 24-unit grid. */
internal class PanelIcon(context: Context, private val glyph: Glyph, color: Int) : View(context) {
    private val pen = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        this.color = color
        style = Paint.Style.STROKE
        strokeCap = Paint.Cap.ROUND
        strokeJoin = Paint.Join.ROUND
        strokeWidth = 1.9f
    }
    private val path = Path()

    override fun onDraw(canvas: Canvas) = with(canvas) {
        scale(width / 24f, height / 24f)
        fun line(x: Float, y: Float, a: Float, b: Float) = drawLine(x, y, a, b, pen)
        fun box(x: Float, y: Float, a: Float, b: Float) = drawRoundRect(x, y, a, b, 2f, 2f, pen)
        when (glyph) {
            Glyph.REFRESH -> {
                drawArc(3.5f, 3.5f, 20.5f, 20.5f, 0f, 322f, false, pen)
                line(19f, 2f, 19f, 7f)
                line(19f, 7f, 14f, 7f)
            }
            Glyph.CPU -> {
                box(5f, 5f, 19f, 19f)
                box(9f, 9f, 15f, 15f)
                for (v in 8..16 step 4) {
                    val p = v.toFloat()
                    line(p, 2f, p, 5f)
                    line(p, 19f, p, 22f)
                    line(2f, p, 5f, p)
                    line(19f, p, 22f, p)
                }
            }
            Glyph.GLOBE -> {
                drawCircle(12f, 12f, 9.5f, pen)
                drawOval(8f, 2.5f, 16f, 21.5f, pen)
                line(3f, 12f, 21f, 12f)
            }
            Glyph.COPY -> {
                box(8f, 8f, 21f, 21f)
                path.reset()
                path.moveTo(5f, 16f)
                path.quadTo(3f, 16f, 3f, 14f)
                path.lineTo(3f, 5f)
                path.quadTo(3f, 3f, 5f, 3f)
                path.lineTo(14f, 3f)
                path.quadTo(16f, 3f, 16f, 5f)
                drawPath(path, pen)
            }
            Glyph.PORT -> {
                line(6f, 21f, 10f, 3f)
                line(14f, 21f, 18f, 3f)
                line(4f, 8f, 21f, 8f)
                line(3f, 16f, 20f, 16f)
            }
            Glyph.LOCK -> {
                box(4f, 10f, 20f, 21f)
                drawArc(7f, 2f, 17f, 12f, 180f, 180f, false, pen)
                line(7f, 7f, 7f, 10f)
                line(17f, 7f, 17f, 10f)
                line(12f, 15f, 12f, 17f)
            }
            Glyph.SHIELD -> {
                path.reset()
                path.moveTo(12f, 2f)
                path.lineTo(20f, 5f)
                path.lineTo(20f, 11f)
                path.quadTo(20f, 18f, 12f, 22f)
                path.quadTo(4f, 18f, 4f, 11f)
                path.lineTo(4f, 5f)
                path.close()
                drawPath(path, pen)
                line(8.5f, 12f, 11f, 14.5f)
                line(11f, 14.5f, 16f, 9f)
            }
            Glyph.NEXT -> {
                line(9f, 5f, 16f, 12f)
                line(16f, 12f, 9f, 19f)
            }
            Glyph.OPEN -> {
                line(5f, 19f, 19f, 5f)
                line(7f, 5f, 19f, 5f)
                line(19f, 5f, 19f, 17f)
            }
        }
    }
}
