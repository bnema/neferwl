#version 450
#ifndef SINGLE_RESOURCE
#extension GL_EXT_nonuniform_qualifier : require
#endif
// Draws a solid fill, a client dmabuf (sampled image) or a client wl_shm
// buffer (B8G8R8A8 words in a storage buffer). Client pixels are
// premultiplied, as Wayland buffers are: the pipeline blends ONE,
// ONE_MINUS_SRC_ALPHA. Scaled draws filter linearly; 1:1 draws read the
// texel under the fragment, pixel exact.

layout(location = 0) in Parameters {
    flat vec4 map;
    flat vec4 mapy;
    flat vec4 color;
    flat vec4 expand;
    flat vec4 crop;
    flat uvec4 buf;
    flat uvec4 misc;
    flat uint resourceIndex;
    flat vec4 round;
    flat vec4 roundInner;
    flat vec2 radii;
    flat uint square;
} d;

#ifdef SINGLE_RESOURCE
layout(set = 0, binding = 0) uniform sampler2D tex;
layout(std430, set = 0, binding = 1) readonly buffer Pixels { uint pixels[]; };
layout(set = 0, binding = 2) uniform sampler2D chromaTex;
#define PIXEL(i) pixels[i]
#else
layout(constant_id = 0) const int resourceCount = 1;
layout(set = 0, binding = 0) uniform sampler2D textures[resourceCount];
layout(std430, set = 0, binding = 1) readonly buffer Pixels { uint pixels[]; } pixelBuffers[resourceCount];
layout(set = 0, binding = 2) uniform sampler2D chromaTextures[resourceCount];
#define tex textures[nonuniformEXT(d.resourceIndex)]
#define chromaTex chromaTextures[nonuniformEXT(d.resourceIndex)]
#define PIXEL(i) pixelBuffers[nonuniformEXT(d.resourceIndex)].pixels[i]
#endif

layout(location = 0) out vec4 color;

const uint modeSolid = 0u;
const uint modeImage = 1u;
const uint flagOpaque = 1u;
const uint flagExact = 2u;
const uint flagPQ = 4u;
const uint flagExtendedLinear = 8u;
const uint flagYUV = 16u;
const uint flagP010 = 32u;
// flagSmooth averages four samples a quarter of a target pixel around the
// point: a thumbnail shrunk under half size keeps thin lines and text.
const uint flagSmooth = 64u;
const uint flagRounded = 128u;
const uint flagRing = 256u;
// flagDrop makes a solid the position hint's pouring drop (dropCoverage).
const uint flagDrop = 512u;

// The HDR composition target holds linear BT.709 in SDR-white units.
vec3 decodeSRGB(vec3 v) {
    return mix(v / 12.92, pow((v + 0.055) / 1.055, vec3(2.4)), greaterThan(v, vec3(0.04045)));
}
// Mirror SDRExpansionCurve.Apply/ApplyRGB on straight (unpremultiplied)
// linear RGB. main re-premultiplies afterwards, before opacity and coverage.
vec3 expandSDR(vec3 v) {
    // YUV reconstruction can undershoot zero. Clamp only expanded content.
    v = max(v, vec3(0.0));
    vec3 rgb = d.expand.w == 1.0 ? decodeSRGB(v) : pow(v, vec3(2.2));
    float m = max(rgb.r, max(rgb.g, rgb.b));
    if (m <= 0.0) return rgb;
    float y = min(m, 1.0);
    float outY;
    if (y <= d.expand.x || d.expand.y == 1.0) outY = y;
    else if (y == 1.0) outY = d.expand.y;
    else {
        float t = y - d.expand.x;
        outY = y + d.expand.z * t * t;
    }
    return rgb * (outY / m);
}
vec3 pqToLinear709(vec3 v, float whiteNits) {
    vec3 p = pow(clamp(v, 0.0, 1.0), vec3(32.0 / 2523.0));
    vec3 nits = pow(max(p - vec3(3424.0 / 4096.0), vec3(0.0)) /
        max(vec3(2413.0 / 128.0) - p * (2392.0 / 128.0), vec3(0.00001)), vec3(16384.0 / 2610.0)) * 10000.0;
    return vec3(
        dot(nits, vec3(1.660491, -0.587641, -0.072850)),
        dot(nits, vec3(-0.124550, 1.132900, -0.008349)),
        dot(nits, vec3(-0.018151, -0.100579, 1.118730))
    ) / whiteNits;
}

// H.273 Y'CbCr 4:2:0 reconstruction in electrical (non-linear) light.
// Type 0 places chroma at x=even luma and halfway between luma rows.
// vec2 coordinates are normalized to the chroma image for linear filtering.
vec4 sampleYUV(vec2 src) {
    ivec2 size = textureSize(tex, 0);
    vec2 luma = clamp(src, d.crop.xy + 0.5, d.crop.zw - 0.5);
    float y = texture(tex, luma / vec2(size)).r;
    // Type 0 chroma is shifted half a luma pixel in x. Clamp in
    // half-resolution texel space before filtering the chroma plane.
    vec2 chroma = clamp((src + vec2(0.5, 0.0)) * 0.5,
        d.crop.xy * 0.5 + 0.5, d.crop.zw * 0.5 - 0.5);
    vec2 chromaUV = chroma * 2.0 / vec2(size);
    vec2 cbcr = texture(chromaTex, chromaUV).rg;
    bool tenBit = (d.misc.y & flagP010) != 0u;
    bool limited = ((d.buf.w >> 8) & 255u) == 2u;
    float maxCode = tenBit ? 1023.0 : 255.0;
    // Packed 10-bit plane views normalize directly to the 0..1023 code range.
    float yOff = limited ? (tenBit ? 64.0 : 16.0) / maxCode : 0.0;
    float yScale = limited ? maxCode / (tenBit ? 876.0 : 219.0) : 1.0;
    float cScale = limited ? maxCode / (tenBit ? 896.0 : 224.0) : 1.0;
    float yy = (y - yOff) * yScale;
    vec2 cc = (cbcr - vec2(tenBit ? 512.0/1023.0 : 128.0/255.0)) * cScale;
    uint coeff = d.buf.w & 255u;
    float kr = coeff == 4u ? 0.299 : coeff == 6u ? 0.2627 : 0.2126;
    float kb = coeff == 4u ? 0.114 : coeff == 6u ? 0.0593 : 0.0722;
    vec3 rgb = vec3(yy + 2.0*(1.0-kr)*cc.y,
        yy - 2.0*kb*(1.0-kb)/(1.0-kr-kb)*cc.x - 2.0*kr*(1.0-kr)/(1.0-kr-kb)*cc.y,
        yy + 2.0*(1.0-kb)*cc.x);
    return vec4(rgb, 1.0);
}

// texel reads buffer pixel p, clamped to the buffer (clamp to edge).
vec4 texel(ivec2 p) {
    p = clamp(p, ivec2(floor(d.crop.xy)), min(ivec2(d.buf.yz) - 1, ivec2(ceil(d.crop.zw)) - 1));
    // Little-endian B,G,R,A bytes: unpack yields (B, G, R, A).
    return unpackUnorm4x8(PIXEL(d.buf.x + uint(p.y) * d.buf.y + uint(p.x))).zyxw;
}

// sampleBuffer reads the client buffer at src (buffer pixels).
vec4 sampleBuffer(vec2 src, bool exact) {
    if (d.misc.x == modeImage && (d.misc.y & flagYUV) != 0u) {
        return sampleYUV(src);
    }
    if (d.misc.x == modeImage) {
        ivec2 size = textureSize(tex, 0);
        vec2 p = clamp(src, d.crop.xy + 0.5, d.crop.zw - 0.5);
        return exact ? texelFetch(tex, clamp(ivec2(floor(p)), ivec2(0), size - 1), 0) : texture(tex, p / vec2(size));
    }
    if (exact) {
        return texel(ivec2(floor(src)));
    }
    // Bilinear: four texel reads around the sample point.
    vec2 p = src - 0.5;
    ivec2 i = ivec2(floor(p));
    vec2 f = p - vec2(i);
    return mix(mix(texel(i), texel(i + ivec2(1, 0)), f.x), mix(texel(i + ivec2(0, 1)), texel(i + ivec2(1, 1)), f.x), f.y);
}

// coverage of the fragment by rect with corners of radius, but the corners
// whose bit is set in d.square (1 top-left, 2 top-right, 4 bottom-left,
// 8 bottom-right) square. A corner's radius fits half the side it shares
// with another rounded corner, the whole side otherwise.
float coverage(vec4 rect, float radius) {
    vec2 p = gl_FragCoord.xy;
    vec2 size = rect.zw - rect.xy;
    float edge = min(min(p.x - rect.x, rect.z - p.x), min(p.y - rect.y, rect.w - p.y));
    float cov = clamp(edge + 0.5, 0.0, 1.0);
    if (radius <= 0.0) return cov;
    for (uint i = 0u; i < 4u; i++) {
        if ((d.square & (1u << i)) != 0u) continue;
        float capX = (d.square & (1u << (i ^ 1u))) != 0u ? size.x : size.x * 0.5;
        float capY = (d.square & (1u << (i ^ 2u))) != 0u ? size.y : size.y * 0.5;
        float r = min(radius, min(capX, capY));
        bool right = (i & 1u) != 0u, bottom = (i & 2u) != 0u;
        vec2 cc = vec2(right ? rect.z - r : rect.x + r, bottom ? rect.w - r : rect.y + r);
        vec2 q = (p - cc) * vec2(right ? 1.0 : -1.0, bottom ? 1.0 : -1.0);
        if (q.x > 0.0 && q.y > 0.0) cov = min(cov, clamp(0.5 - (length(q) - r), 0.0, 1.0));
    }
    return cov;
}

// smin is a smooth minimum of two distances: shapes closer than k melt.
float smin(float a, float b, float k) {
    if (k <= 0.0) return min(a, b);
    float h = max(k - abs(a - b), 0.0) / k;
    return min(a, b) - h * h * k * 0.25;
}

// dropCoverage of the fragment by the position hint's drop, in target
// pixels: three circles, the tail (map.xyz), the head (mapy.xyz) and the
// filling target (crop.xyz), the tail and head joined by a neck of radius
// expand.x, all melted together (smooth union over expand.y). A radius of
// 0 drops the part. A solid draw uses none of these fields otherwise.
float dropCoverage() {
    vec2 p = gl_FragCoord.xy;
    float k = d.expand.y;
    float dist = 1e4;
    if (d.map.z > 0.0) dist = length(p - d.map.xy) - d.map.z;
    if (d.mapy.z > 0.0) dist = smin(dist, length(p - d.mapy.xy) - d.mapy.z, k * 1.5);
    if (d.expand.x > 0.0) {
        vec2 ab = d.mapy.xy - d.map.xy;
        float t = clamp(dot(p - d.map.xy, ab) / max(dot(ab, ab), 1e-6), 0.0, 1.0);
        dist = smin(dist, length(p - d.map.xy - ab * t) - d.expand.x, k * 1.25);
    }
    if (d.crop.z > 0.0) dist = smin(dist, length(p - d.crop.xy) - d.crop.z, k);
    return clamp(0.5 - dist, 0.0, 1.0);
}

void main() {
    vec2 src = d.map.xy + gl_FragCoord.x * d.map.zw + gl_FragCoord.y * d.mapy.xy;
    bool exact = (d.misc.y & flagExact) != 0u;
    vec4 c;
    if (d.misc.x == modeSolid) {
        c = vec4(decodeSRGB(d.color.rgb), d.color.a);
    } else if ((d.misc.y & flagSmooth) != 0u) {
        // Premultiplied samples average without fringes.
        vec2 dx = d.map.zw * 0.25, dy = d.mapy.xy * 0.25;
        c = (sampleBuffer(src - dx - dy, false) + sampleBuffer(src + dx - dy, false) +
            sampleBuffer(src - dx + dy, false) + sampleBuffer(src + dx + dy, false)) * 0.25;
    } else {
        c = sampleBuffer(src, exact);
    }
    if ((d.misc.y & flagOpaque) != 0u) {
        c.a = 1.0;
    }
    if (c.a > 0.0 && d.misc.x != modeSolid) {
        // ext_linear has the protocol's default 80 cd/m² reference white.
        // Keep negative and above-white values in fp16 until the HDR pass.
        vec3 v = c.rgb / c.a;
        vec3 linearRGB = (d.misc.y & flagPQ) != 0u ? pqToLinear709(v, d.color.x) :
            (d.misc.y & flagExtendedLinear) != 0u ? v * (80.0 / d.color.x) : (d.expand.y > 1.0 ? expandSDR(v) : decodeSRGB(v));
        c.rgb = linearRGB * c.a;
    }
    if (d.misc.x != modeSolid) {
        // The surface's alpha modifier; premultiplied, it scales all four.
        c *= d.color.a;
    }
    if ((d.misc.y & flagDrop) != 0u) c *= dropCoverage();
    if ((d.misc.y & flagRounded) != 0u) {
        c *= coverage(d.round, d.radii.x);
        if ((d.misc.y & flagRing) != 0u) c *= 1.0 - coverage(d.roundInner, d.radii.y);
    }
    color = c;
}
