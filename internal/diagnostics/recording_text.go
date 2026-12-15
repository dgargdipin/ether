package diagnostics

import "github.com/braedonsaunders/ether/internal/extend"

var (
	requestText                 = extend.T("The app made a request").Source
	unknownDeviceText           = extend.T("Device not identified. Device-specific playback evidence was omitted.").Source
	pollOnlyText                = extend.T("No playback request was observed in this capture. Poll responses, including HTTP 404, are not a playback failure.").Source
	encoderFailedText           = extend.T("The encoder reported a startup failure.").Source
	playlistWithoutDeliveryText = extend.T("Ether saw a playlist request but could not match it to any video or audio sent.").Source
	databaseSlowText            = extend.T("The database was slow to respond").Source

	observationText = map[Kind]string{
		KindDevice:             extend.T("The device contacted Ether").Source,
		KindPlaybackRequested:  extend.T("Play was pressed").Source,
		KindSourceChosen:       extend.T("Ether picked a copy to play").Source,
		KindSourceRejected:     extend.T("Ether skipped a copy").Source,
		KindStreamRequested:    extend.T("The app asked for the video stream").Source,
		KindEncoderStarted:     extend.T("Video conversion started").Source,
		KindEncoderFailed:      extend.T("Video conversion failed to start").Source,
		KindMediaRequest:       extend.T("The app asked for video").Source,
		KindMediaBytes:         extend.T("Ether sent video").Source,
		KindTimelineReceived:   extend.T("The app reported where it was in the video").Source,
		KindPoll:               extend.T("The app checked in").Source,
		KindTranscodeDecision:  extend.T("Ether decided how to convert the video").Source,
		KindPlaybackDecision:   extend.T("Ether decided how to play it").Source,
		KindClientCapabilities: extend.T("The app said what it can play").Source,
		KindRequestStarted:     extend.T("Ether received a playback request").Source,
	}
	serverSignalText = map[string]string{
		"sqlite writer waited":      extend.T("Ether waited to write to the database").Source,
		"store: slow query":         databaseSlowText,
		"store: slow tx begin":      databaseSlowText,
		"stream release validation": extend.T("Ether checked a copy for playback").Source,
	}
)

// ObservationText supplies the same catalogue source for Evidence and saved timelines.
func ObservationText(o Observation) string {
	if o.Kind == KindServerSignal {
		if text := serverSignalText[o.Code]; text != "" {
			return text
		}
	}
	if o.Kind == KindPlaybackReported {
		return observationText[KindTimelineReceived]
	}
	if text := observationText[o.Kind]; text != "" {
		return text
	}
	return requestText
}

// IsRecordingText matches catalogue keys used by saved recording events.
func IsRecordingText(text string) bool {
	switch text {
	case requestText, unknownDeviceText, pollOnlyText, encoderFailedText, playlistWithoutDeliveryText:
		return true
	}
	for _, message := range observationText {
		if text == message {
			return true
		}
	}
	for _, message := range serverSignalText {
		if text == message {
			return true
		}
	}
	return false
}
