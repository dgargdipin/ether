package transcode

import "testing"

func TestProbeStereoLayout(t *testing.T) {
	for fields, want := range map[string]string{
		`"tags":{"STEREO_MODE":"left_right"}`:                                       "SBS",
		`"side_data_list":[{"side_data_type":"Stereo 3D","type":"top and bottom"}]`: "TAB",
		`"view_ids_available":""`:                                                   "",
		`"view_ids_available":"0,1"`:                                                "MVC",
		`"view_ids_available":[0,1]`:                                                "MVC",
		`"tags":{"stereo_mode":"mono"}`:                                             "2D",
	} {
		data := `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264",` + fields + `}]}`
		info, err := ParseProbe([]byte(data))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Video().Stereo3D; got != want {
			t.Errorf("layout for %s = %q, want %q", fields, got, want)
		}
	}
}
