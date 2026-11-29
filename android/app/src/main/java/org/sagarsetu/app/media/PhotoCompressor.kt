package org.sagarsetu.app.media

import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.Matrix
import androidx.exifinterface.media.ExifInterface
import java.io.File

/**
 * Shrinks a camera photo for 2G upload, and strips all metadata.
 *
 * Decoding to pixels and re-encoding as JPEG writes no EXIF at all, so GPS
 * coordinates, device model and serial numbers in the original are dropped.
 * The report already carries its location, deliberately and with the user's
 * consent. Orientation is applied to the pixels first, so the image still
 * displays upright.
 *
 * Typical result: a 4 MB / 12 MP photo becomes about 150–300 KB at 1600 px.
 */
object PhotoCompressor {
    const val MAX_EDGE = 1600
    const val QUALITY = 75

    fun compress(input: File, output: File, maxEdge: Int = MAX_EDGE, quality: Int = QUALITY): File {
        val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
        BitmapFactory.decodeFile(input.absolutePath, bounds)
        require(bounds.outWidth > 0 && bounds.outHeight > 0) { "not an image" }

        // Power-of-two subsampling while decoding keeps peak memory low on
        // low-end phones (never decode 12 MP to full size).
        var sample = 1
        while (maxOf(bounds.outWidth, bounds.outHeight) / (sample * 2) >= maxEdge) sample *= 2
        val decoded = BitmapFactory.decodeFile(input.absolutePath, BitmapFactory.Options().apply { inSampleSize = sample })
            ?: error("decode failed")

        val rotation = when (ExifInterface(input.absolutePath).getAttributeInt(ExifInterface.TAG_ORIENTATION, ExifInterface.ORIENTATION_NORMAL)) {
            ExifInterface.ORIENTATION_ROTATE_90 -> 90f
            ExifInterface.ORIENTATION_ROTATE_180 -> 180f
            ExifInterface.ORIENTATION_ROTATE_270 -> 270f
            else -> 0f
        }
        val scale = minOf(1f, maxEdge.toFloat() / maxOf(decoded.width, decoded.height))
        val matrix = Matrix().apply {
            postScale(scale, scale)
            postRotate(rotation)
        }
        val finalBitmap = Bitmap.createBitmap(decoded, 0, 0, decoded.width, decoded.height, matrix, true)
        output.outputStream().use { finalBitmap.compress(Bitmap.CompressFormat.JPEG, quality, it) }
        if (finalBitmap !== decoded) finalBitmap.recycle()
        decoded.recycle()
        return output
    }
}
