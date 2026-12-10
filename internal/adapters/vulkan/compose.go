package vulkan

import (
	"github.com/bnema/neferwl/internal/domain"

	_ "embed"
	"encoding/binary"
	"image"
	"math"
	"os"
	"unsafe"

	vk "bnema.dev/purego-vulkan/vulkan"
)

// Composition draws quads in paint order inside one dynamic rendering
// pass. Each batch binds a frame-slot-owned draw buffer and resource table,
// then draws all its quads as instances. Client pixels are premultiplied,
// hence the blend ONE, ONE_MINUS_SRC_ALPHA; opaque draws force alpha to 1.

//go:generate glslc -O --target-env=vulkan1.3 shaders/compose.vert -o shaders/compose.vert.spv
//go:generate glslc -O --target-env=vulkan1.3 shaders/compose.frag -o shaders/compose.frag.spv
//go:generate glslc -O --target-env=vulkan1.3 shaders/compose_hdr.frag -o shaders/compose_hdr.frag.spv
//go:generate glslc -O --target-env=vulkan1.3 -DSINGLE_RESOURCE shaders/compose.frag -o shaders/compose_single.frag.spv
//go:generate glslc -O --target-env=vulkan1.3 -DSINGLE_RESOURCE shaders/compose_hdr.frag -o shaders/compose_hdr_single.frag.spv
//go:generate glslc -O --target-env=vulkan1.3 shaders/hdr.vert -o shaders/hdr.vert.spv
//go:generate glslc -O --target-env=vulkan1.3 shaders/hdr.frag -o shaders/hdr.frag.spv

var (
	//go:embed shaders/compose.vert.spv
	composeVert []byte
	//go:embed shaders/compose.frag.spv
	composeFrag []byte
	//go:embed shaders/compose_hdr.frag.spv
	composeHDRFrag []byte
	//go:embed shaders/compose_single.frag.spv
	composeSingleFrag []byte
	//go:embed shaders/compose_hdr_single.frag.spv
	composeHDRSingleFrag []byte
)

// Draw modes and flags (shaders: modeSolid, modeImage, flag*).
const (
	modeSolid  = 0
	modeImage  = 1
	modeBuffer = 2

	flagOpaque         = 1
	flagExact          = 2
	flagPQ             = 4
	flagExtendedLinear = 8
	flagYUV            = 16
	flagP010           = 32
	// flagSmooth supersamples a buffer shrunk under half size (overview
	// previews): four bilinear samples per pixel instead of one.
	flagSmooth  = 64
	flagRounded = 128
	flagRing    = 256
	// flagDrop clips a solid to the position hint's pouring drop: the
	// shader reads its shape from map, mapy, crop and expand.
	flagDrop = 512
)

// drawParameters is the parameter portion of the shaders' std430 Draw.
type drawParameters struct {
	rect   [4]int32
	mapv   [4]float32
	mapy   [4]float32
	color  [4]float32
	expand [4]float32
	crop   [4]float32
	buf    [4]uint32
	misc   [4]uint32
}

// draw is one quad of a frame.
type draw struct {
	win               domain.WindowID
	seq               uint64
	round, roundInner [4]float32
	radii             [2]uint32
	// square is the corner mask of a rounded draw: set bits (cornerTopLeft
	// ...) are square corners.
	square uint32
	pc     drawParameters
	shm    *shmCopy
	im     *imported // sampled client dmabuf, for ownership barriers
	// acquire is the content's explicit-sync fence (nil: implicit).
	acquire *os.File
}

// composer is the pipeline state and the objects every draw can bind.
type composer struct {
	setLayout   vk.DescriptorSetLayout
	layout      vk.PipelineLayout
	pipeline    vk.Pipeline
	hdrPipeline vk.Pipeline
	sampler     vk.Sampler
	// Placeholders for the binding a draw does not use: every binding
	// the shader declares must be valid.
	dummyImage  vk.Image
	dummyMemory vk.DeviceMemory
	dummyView   vk.ImageView
	dummyBuffer gpuBuffer
	// resources is the number of resource slots per batch (one without
	// nonuniform descriptor indexing); indexing selects the shader variant.
	resources uint32
	indexing  bool
}

func (r *Renderer) createComposer() error {
	d, c := r.gpu.dd, &r.compose
	bindings := []vk.DescriptorSetLayoutBinding{
		{Binding: 0, DescriptorType: vk.DescriptorTypeCombinedImageSampler, DescriptorCount: c.resources, StageFlags: vk.ShaderStageFragmentBit},
		{Binding: 1, DescriptorType: vk.DescriptorTypeStorageBuffer, DescriptorCount: c.resources, StageFlags: vk.ShaderStageFragmentBit},
		{Binding: 2, DescriptorType: vk.DescriptorTypeCombinedImageSampler, DescriptorCount: c.resources, StageFlags: vk.ShaderStageFragmentBit},
		{Binding: 3, DescriptorType: vk.DescriptorTypeStorageBuffer, DescriptorCount: 1, StageFlags: vk.ShaderStageVertexBit},
	}
	sli := vk.DescriptorSetLayoutCreateInfo{SType: vk.StructureTypeDescriptorSetLayoutCreateInfo, BindingCount: uint32(len(bindings)), Bindings: &bindings[0]}
	if err := r.noteLoss(checked("vkCreateDescriptorSetLayout", d.CreateDescriptorSetLayout(r.gpu.device, &sli, nil, &c.setLayout))); err != nil {
		return err
	}
	pli := vk.PipelineLayoutCreateInfo{SType: vk.StructureTypePipelineLayoutCreateInfo, SetLayoutCount: 1, SetLayouts: &c.setLayout}
	if err := r.noteLoss(checked("vkCreatePipelineLayout", d.CreatePipelineLayout(r.gpu.device, &pli, nil, &c.layout))); err != nil {
		return err
	}
	si := vk.SamplerCreateInfo{SType: vk.StructureTypeSamplerCreateInfo, MagFilter: vk.FilterLinear, MinFilter: vk.FilterLinear, AddressModeU: vk.SamplerAddressModeClampToEdge, AddressModeV: vk.SamplerAddressModeClampToEdge, AddressModeW: vk.SamplerAddressModeClampToEdge}
	if err := r.noteLoss(checked("vkCreateSampler", d.CreateSampler(r.gpu.device, &si, nil, &c.sampler))); err != nil {
		return err
	}
	if err := r.createPipeline(); err != nil {
		return err
	}
	return r.createDummies()
}

func (r *Renderer) createPipeline() error {
	fragment := composeFrag
	if !r.compose.indexing {
		fragment = composeSingleFrag
	}
	if err := r.createComposePipeline(fragment, vk.FormatB8g8r8a8Unorm, &r.compose.pipeline); err != nil {
		return err
	}
	return nil
}

func (r *Renderer) createComposePipeline(fragment []byte, format vk.Format, pipeline *vk.Pipeline) error {
	resourceCount := r.compose.resources
	entry := vk.SpecializationMapEntry{ConstantID: 0, Size: 4}
	specialization := vk.SpecializationInfo{MapEntryCount: 1, MapEntries: &entry, DataSize: 4, Data: unsafe.Pointer(&resourceCount)}
	return r.createGraphicsPipeline(composeVert, fragment, format, r.compose.layout, true, &specialization, pipeline)
}

func (r *Renderer) createGraphicsPipeline(vertex, fragment []byte, format vk.Format, layout vk.PipelineLayout, blend bool, specialization *vk.SpecializationInfo, pipeline *vk.Pipeline) error {
	d := r.gpu.dd
	vert, err := r.shaderModule(vertex)
	if err != nil {
		return err
	}
	defer func() {
		if !r.lost {
			d.DestroyShaderModule(r.gpu.device, vert, nil)
		}
	}()
	frag, err := r.shaderModule(fragment)
	if err != nil {
		return err
	}
	defer func() {
		if !r.lost {
			d.DestroyShaderModule(r.gpu.device, frag, nil)
		}
	}()
	main := []byte("main\x00")
	stages := []vk.PipelineShaderStageCreateInfo{
		{SType: vk.StructureTypePipelineShaderStageCreateInfo, Stage: vk.ShaderStageVertexBit, Module: vert, Name: &main[0]},
		{SType: vk.StructureTypePipelineShaderStageCreateInfo, Stage: vk.ShaderStageFragmentBit, Module: frag, Name: &main[0], SpecializationInfo: specialization},
	}
	vertexInput := vk.PipelineVertexInputStateCreateInfo{SType: vk.StructureTypePipelineVertexInputStateCreateInfo}
	assembly := vk.PipelineInputAssemblyStateCreateInfo{SType: vk.StructureTypePipelineInputAssemblyStateCreateInfo, Topology: vk.PrimitiveTopologyTriangleList}
	// The target size is fixed for the renderer's life: static viewport.
	viewport := vk.Viewport{Width: float32(r.width), Height: float32(r.height), MaxDepth: 1}
	scissor := vk.Rect2D{Extent: vk.Extent2D{Width: uint32(r.width), Height: uint32(r.height)}}
	viewportState := vk.PipelineViewportStateCreateInfo{SType: vk.StructureTypePipelineViewportStateCreateInfo, ViewportCount: 1, Viewports: &viewport, ScissorCount: 1, Scissors: &scissor}
	raster := vk.PipelineRasterizationStateCreateInfo{SType: vk.StructureTypePipelineRasterizationStateCreateInfo, PolygonMode: vk.PolygonModeFill, CullMode: vk.CullModeNone, FrontFace: vk.FrontFaceCounterClockwise, LineWidth: 1}
	multisample := vk.PipelineMultisampleStateCreateInfo{SType: vk.StructureTypePipelineMultisampleStateCreateInfo, RasterizationSamples: vk.SampleCount1Bit}
	attachment := vk.PipelineColorBlendAttachmentState{
		BlendEnable:         1,
		SrcColorBlendFactor: vk.BlendFactorOne, DstColorBlendFactor: vk.BlendFactorOneMinusSrcAlpha, ColorBlendOp: vk.BlendOpAdd,
		SrcAlphaBlendFactor: vk.BlendFactorOne, DstAlphaBlendFactor: vk.BlendFactorOneMinusSrcAlpha, AlphaBlendOp: vk.BlendOpAdd,
		ColorWriteMask: vk.ColorComponentRBit | vk.ColorComponentGBit | vk.ColorComponentBBit | vk.ColorComponentABit,
	}
	if !blend {
		attachment.BlendEnable = 0
	} else {
		// Composed images are opaque: every pass clears alpha to 1 and no
		// draw writes it, so readbacks (Read, CopyTo into ARGB8888 dmabufs)
		// carry alpha 0xff. The blend factors use source alpha only.
		attachment.ColorWriteMask = vk.ColorComponentRBit | vk.ColorComponentGBit | vk.ColorComponentBBit
	}
	blendState := vk.PipelineColorBlendStateCreateInfo{SType: vk.StructureTypePipelineColorBlendStateCreateInfo, AttachmentCount: 1, Attachments: &attachment}
	rendering := vk.PipelineRenderingCreateInfo{SType: vk.StructureTypePipelineRenderingCreateInfo, ColorAttachmentCount: 1, ColorAttachmentFormats: &format}
	gpi := vk.GraphicsPipelineCreateInfo{
		SType: vk.StructureTypeGraphicsPipelineCreateInfo, Next: unsafe.Pointer(&rendering),
		StageCount: 2, Stages: &stages[0], VertexInputState: &vertexInput, InputAssemblyState: &assembly,
		ViewportState: &viewportState, RasterizationState: &raster, MultisampleState: &multisample,
		ColorBlendState: &blendState, Layout: layout, BasePipelineIndex: -1,
	}
	return r.noteLoss(checked("vkCreateGraphicsPipelines", d.CreateGraphicsPipelines(r.gpu.device, 0, 1, &gpi, nil, pipeline)))
}

// createDummies makes the placeholder image (1×1, shader-read layout) and
// buffer used by resource-table entries a draw does not sample.
func (r *Renderer) createDummies() error {
	d, c := r.gpu.dd, &r.compose
	ii := vk.ImageCreateInfo{SType: vk.StructureTypeImageCreateInfo, ImageType: vk.ImageType2d, Format: vk.FormatB8g8r8a8Unorm, Extent: vk.Extent3D{Width: 1, Height: 1, Depth: 1}, MipLevels: 1, ArrayLayers: 1, Samples: vk.SampleCount1Bit, Tiling: vk.ImageTilingOptimal, Usage: vk.ImageUsageSampledBit, SharingMode: vk.SharingModeExclusive, InitialLayout: vk.ImageLayoutUndefined}
	if err := r.noteLoss(checked("vkCreateImage(dummy)", d.CreateImage(r.gpu.device, &ii, nil, &c.dummyImage))); err != nil {
		return err
	}
	var req vk.MemoryRequirements
	d.GetImageMemoryRequirements(r.gpu.device, c.dummyImage, &req)
	kind, err := r.findMemoryType(req.MemoryTypeBits, vk.MemoryPropertyDeviceLocalBit)
	if err != nil {
		return err
	}
	alloc := vk.MemoryAllocateInfo{SType: vk.StructureTypeMemoryAllocateInfo, AllocationSize: req.Size, MemoryTypeIndex: kind}
	if err := r.noteLoss(checked("vkAllocateMemory(dummy)", d.AllocateMemory(r.gpu.device, &alloc, nil, &c.dummyMemory))); err != nil {
		return err
	}
	if err := r.noteLoss(checked("vkBindImageMemory(dummy)", d.BindImageMemory(r.gpu.device, c.dummyImage, c.dummyMemory, 0))); err != nil {
		return err
	}
	if c.dummyView, err = r.imageView(c.dummyImage, vk.FormatB8g8r8a8Unorm); err != nil {
		return err
	}
	if err := r.newGPUBuffer(&c.dummyBuffer, 16); err != nil {
		return err
	}
	// Move the placeholder image to the layout every draw declares.
	return r.oneShot(func(cmd vk.CommandBuffer) {
		b := vk.ImageMemoryBarrier{SType: vk.StructureTypeImageMemoryBarrier, OldLayout: vk.ImageLayoutUndefined, NewLayout: vk.ImageLayoutShaderReadOnlyOptimal, DstAccessMask: vk.AccessShaderReadBit, SrcQueueFamilyIndex: queueFamilyIgnored, DstQueueFamilyIndex: queueFamilyIgnored, Image: c.dummyImage, SubresourceRange: colorRange}
		d.CmdPipelineBarrier(cmd, vk.PipelineStageTopOfPipeBit, vk.PipelineStageFragmentShaderBit, 0, 0, nil, 0, nil, 1, &b)
	})
}

func (r *Renderer) destroyComposer() {
	if r.lost {
		return
	}
	c := &r.compose
	r.freeGPUBuffer(&c.dummyBuffer)
	if c.dummyView != 0 {
		r.gpu.dd.DestroyImageView(r.gpu.device, c.dummyView, nil)
	}
	if c.dummyImage != 0 {
		r.gpu.dd.DestroyImage(r.gpu.device, c.dummyImage, nil)
	}
	if c.dummyMemory != 0 {
		r.gpu.dd.FreeMemory(r.gpu.device, c.dummyMemory, nil)
	}
	if c.sampler != 0 {
		r.gpu.dd.DestroySampler(r.gpu.device, c.sampler, nil)
	}
	if c.pipeline != 0 {
		r.gpu.dd.DestroyPipeline(r.gpu.device, c.pipeline, nil)
	}
	if c.hdrPipeline != 0 {
		r.gpu.dd.DestroyPipeline(r.gpu.device, c.hdrPipeline, nil)
	}
	if c.layout != 0 {
		r.gpu.dd.DestroyPipelineLayout(r.gpu.device, c.layout, nil)
	}
	if c.setLayout != 0 {
		r.gpu.dd.DestroyDescriptorSetLayout(r.gpu.device, c.setLayout, nil)
	}
	*c = composer{}
}

func (r *Renderer) shaderModule(code []byte) (vk.ShaderModule, error) {
	// SPIR-V is read as words: copy into a uint32-aligned slice.
	words := make([]uint32, len(code)/4)
	for i := range words {
		words[i] = binary.LittleEndian.Uint32(code[i*4:])
	}
	info := vk.ShaderModuleCreateInfo{SType: vk.StructureTypeShaderModuleCreateInfo, CodeSize: uintptr(len(words) * 4), Code: &words[0]}
	var m vk.ShaderModule
	return m, r.noteLoss(checked("vkCreateShaderModule", r.gpu.dd.CreateShaderModule(r.gpu.device, &info, nil, &m)))
}

var colorRange = vk.ImageSubresourceRange{AspectMask: vk.ImageAspectColorBit, LevelCount: 1, LayerCount: 1}

// imageView makes a 2D color view of an image.
func (r *Renderer) imageView(img vk.Image, format vk.Format) (vk.ImageView, error) {
	info := vk.ImageViewCreateInfo{SType: vk.StructureTypeImageViewCreateInfo, Image: img, ViewType: vk.ImageViewType2d, Format: format, SubresourceRange: colorRange}
	var v vk.ImageView
	return v, r.noteLoss(checked("vkCreateImageView", r.gpu.dd.CreateImageView(r.gpu.device, &info, nil, &v)))
}

// createView makes the color attachment view of a target image.
func (r *Renderer) createView(t *target) (err error) {
	t.view, err = r.imageView(t.image, vk.FormatB8g8r8a8Unorm)
	return err
}

// fillDraw is a solid rect of c.
func (r *Renderer) fillDraw(rect image.Rectangle, c [3]uint8) draw {
	dr := draw{}
	dr.pc.rect = [4]int32{int32(rect.Min.X), int32(rect.Min.Y), int32(rect.Max.X), int32(rect.Max.Y)}
	dr.pc.color = [4]float32{float32(c[0]) / 255, float32(c[1]) / 255, float32(c[2]) / 255, 1}
	dr.pc.misc = [4]uint32{modeSolid, 0, uint32(r.width), uint32(r.height)}
	return dr
}

// solidDraw is the quad of a single-pixel buffer. Opaque forces alpha to 1
// keeping rgb, like the shader's flagOpaque does for client pixels; Fade
// scales the four premultiplied channels. The shader decodes the rgb of a
// solid on HDR outputs, so there it is pre-encoded such that the decode
// yields the linear premultiplied color.
func (r *Renderer) solidDraw(rect image.Rectangle, content *domain.SurfaceContent, curve domain.SDRExpansionCurve) draw {
	solid := content.Solid
	c := [4]float32{solid.R, solid.G, solid.B, solid.A}
	if content.Opaque {
		c[3] = 1
	}
	k := 1 - max(0, min(1, content.Fade))
	c[0], c[1], c[2], c[3] = c[0]*k, c[1]*k, c[2]*k, c[3]*k
	if a := float64(c[3]); r.hdrNits > 0 && a > 0 {
		straight := func(ch float32) float64 {
			return max(0, min(1, float64(ch)/a))
		}
		rr, gg, bb := curve.LinearSolid(straight(c[0]), straight(c[1]), straight(c[2]), content.Color.PlainSDR())
		c[0], c[1], c[2] = float32(linearToSRGB(rr*a)), float32(linearToSRGB(gg*a)), float32(linearToSRGB(bb*a))
	}
	dr := r.fillDraw(rect, [3]uint8{})
	dr.pc.color = c
	return dr
}

// fadeSolid scales a solid draw's premultiplied color by k (a window's
// fade). The shader decodes a solid's rgb on HDR outputs: there the rgb is
// re-encoded so the decode yields the scaled linear premultiplied color, as
// solidDraw does.
func (r *Renderer) fadeSolid(dr *draw, k float32) {
	c := &dr.pc.color
	if r.hdrNits > 0 {
		for i := range 3 {
			c[i] = float32(linearToSRGB(srgbToLinear(float64(c[i])) * float64(k)))
		}
	} else {
		c[0], c[1], c[2] = c[0]*k, c[1]*k, c[2]*k
	}
	c[3] *= k
}

// dimDraw is premultiplied black: blending ONE, ONE_MINUS_SRC_ALPHA
// leaves the destination at (1-alpha) of its previous value.
func (r *Renderer) dimDraw(rect image.Rectangle, alpha float64) draw {
	dr := r.fillDraw(rect, [3]uint8{})
	dr.pc.color[3] = float32(dimAlpha(alpha, r.hdrNits > 0))
	return dr
}

// dimAlpha is the blend alpha of a dim. SDR blends sRGB-encoded values:
// white becomes (1-alpha) encoded. HDR blends linear light, where the same
// alpha looks far weaker; it gets the alpha that turns reference white into
// the linear light of that SDR result. Brighter HDR highlights stay a
// little brighter than an exact perceptual match.
func dimAlpha(alpha float64, hdr bool) float64 {
	alpha = max(0, min(1, alpha))
	if hdr {
		alpha = 1 - srgbToLinear(1-alpha)
	}
	return alpha
}

// contentDraw draws the visible rect of a w×h buffer mapped onto full
// (target pixels) through the inverse of its buffer transform t. exact: the
// buffer is drawn at its size.
func (r *Renderer) contentDraw(rect, full image.Rectangle, w, h int, source [4]float32, t domain.BufferTransform, mode uint32, opaque bool) draw {
	var dr draw
	if source[2] <= 0 {
		source = [4]float32{0, 0, float32(w), float32(h)}
	}
	// The crop in the surface's axes: its sides swap for a rotation.
	iw, ih := t.Size(int(source[2]), int(source[3]))
	cw, ch := float64(iw), float64(ih)
	// src maps a target point to buffer pixels: affine, so its value at
	// the target origin and its steps along x and y define it.
	src := func(x, y float64) (float64, float64) {
		bx, by := t.ToBuffer((x-float64(full.Min.X))*cw/float64(full.Dx()), (y-float64(full.Min.Y))*ch/float64(full.Dy()), cw, ch)
		return float64(source[0]) + bx, float64(source[1]) + by
	}
	ox, oy := src(0, 0)
	xx, xy := src(1, 0)
	yx, yy := src(0, 1)
	dr.pc.rect = [4]int32{int32(rect.Min.X), int32(rect.Min.Y), int32(rect.Max.X), int32(rect.Max.Y)}
	dr.pc.mapv = [4]float32{float32(ox), float32(oy), float32(xx - ox), float32(xy - oy)}
	dr.pc.mapy = [4]float32{float32(yx - ox), float32(yy - oy), 0, 0}
	dr.pc.crop = [4]float32{source[0], source[1], source[0] + source[2], source[1] + source[3]}
	flags := uint32(0)
	if opaque {
		flags |= flagOpaque
	}
	if float64(full.Dx()) == cw && float64(full.Dy()) == ch && cw == float64(int(cw)) && ch == float64(int(ch)) {
		flags |= flagExact
	}
	if float64(full.Dx()) < cw/2 || float64(full.Dy()) < ch/2 {
		flags |= flagSmooth
	}
	dr.pc.misc = [4]uint32{mode, flags, uint32(r.width), uint32(r.height)}
	// color.a is the opacity of a content draw (wp_alpha_modifier_v1).
	dr.pc.color[3] = 1
	return dr
}

// recordDraws draws batches in one rendering pass that clears view to bg, or
// keeps its contents (keep).
func (r *Renderer) recordDraws(cmd vk.CommandBuffer, view vk.ImageView, bg [3]uint8, batches []*composeBatch, keep bool) {
	d, c := r.gpu.dd, &r.compose
	clear := vk.ClearValue{math.Float32bits(float32(bg[0]) / 255), math.Float32bits(float32(bg[1]) / 255), math.Float32bits(float32(bg[2]) / 255), math.Float32bits(1)}
	if r.hdrNits > 0 {
		for i := 0; i < 3; i++ {
			clear[i] = math.Float32bits(float32(srgbToLinear(float64(bg[i]) / 255)))
		}
	}
	attachment, info := &r.call.attach, &r.call.render
	*attachment = vk.RenderingAttachmentInfo{SType: vk.StructureTypeRenderingAttachmentInfo, ImageView: view, ImageLayout: vk.ImageLayoutColorAttachmentOptimal, LoadOp: vk.AttachmentLoadOpClear, StoreOp: vk.AttachmentStoreOpStore, ClearValue: clear}
	if keep {
		attachment.LoadOp = vk.AttachmentLoadOpLoad
	}
	*info = vk.RenderingInfo{SType: vk.StructureTypeRenderingInfo, RenderArea: vk.Rect2D{Extent: vk.Extent2D{Width: uint32(r.width), Height: uint32(r.height)}}, LayerCount: 1, ColorAttachmentCount: 1, ColorAttachments: attachment}
	d.CmdBeginRendering(cmd, info)
	pipeline := c.pipeline
	if r.hdrNits > 0 {
		pipeline = c.hdrPipeline
	}
	d.CmdBindPipeline(cmd, vk.PipelineBindPointGraphics, pipeline)
	for i := range batches {
		batch := batches[i]
		d.CmdBindDescriptorSets(cmd, vk.PipelineBindPointGraphics, c.layout, 0, 1, &batch.set, 0, nil)
		d.CmdDraw(cmd, 6, batch.count, 0, 0)
	}
	d.CmdEndRendering(cmd)
}
