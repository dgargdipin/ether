package core

// ChannelPictureLimit names what holds a channel's picture where it is.
type ChannelPictureLimit string

const (
	ChannelPictureUnlimited ChannelPictureLimit = "none"       // the full 4K picture
	ChannelPictureProcessor ChannelPictureLimit = "processor"  // the processor encodes and is too slow
	ChannelPictureGraphics  ChannelPictureLimit = "graphics"   // the graphics card or its transfers are too slow
	ChannelPictureUntested  ChannelPictureLimit = "untested"   // 4K has not been measured here yet
	ChannelPictureMemory    ChannelPictureLimit = "memory"     // no room for 4K pictures
	ChannelPictureSource    ChannelPictureLimit = "source"     // no better copy of the programme is ready
	ChannelPictureViewer    ChannelPictureLimit = "viewer"     // every viewer asked for a smaller picture
	ChannelPictureBusy      ChannelPictureLimit = "busy"       // lowered for now to keep playing smoothly
	ChannelPictureNextStart ChannelPictureLimit = "next_start" // 4K is possible once the channel starts again
)

// ChannelPicture is the best picture a running library channel is sending.
// The zero value means that the channel is not running.
type ChannelPicture struct {
	Height int
	// BitrateKbps is measured over the media published in about the last half
	// minute. It is 0 until enough has been published.
	BitrateKbps int
	Limit       ChannelPictureLimit
	Reason      string // one plain English sentence for the owner
}
