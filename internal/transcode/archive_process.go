package transcode

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"
)

func (m *Manager) startArchiveRunFor(ctx context.Context, ffmpeg string, spec runSpec, dir string, stdout, stderr *lineWriter) (Process, []string, error) {
	relay, err := newRawSocket()
	if err != nil {
		return nil, nil, err
	}
	stopAccept := context.AfterFunc(ctx, relay.close)
	defer stopAccept()

	args := []string{"-hide_banner", "-nostdin", "-loglevel", "warning", "-nostats", "-y", "-progress", "pipe:1",
		"-protocol_whitelist", "tcp", "-f", "mpegts", "-i", relay.url(),
		"-map", "0:v:0", "-map", "0:a:0?", "-c", "copy",
		"-hls_segment_options", fmt.Sprintf("pes_payload_size=0:mpegts_start_pid=%d", archiveVideoPID)}
	args = append(args, hlsMuxArgs(spec)...)
	muxer, err := m.runner.Start(Command{Path: ffmpeg, Args: args, Dir: dir, Stdout: stdout, Stderr: stderr, Background: true})
	if err != nil {
		relay.close()
		if muxer != nil {
			muxer.Stop()
		}
		return nil, args, fmt.Errorf("start archive segmenter: %w", err)
	}

	// Bound startup even if a replacement runner never reads its input.
	_ = relay.ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	conn, err := relay.accept()
	if err != nil {
		relay.close()
		muxer.Stop()
		return nil, args, err
	}
	filter := &archiveSEIWriter{dst: conn, from: archiveRecoveryPoint, to: archiveMaskedRecoveryPoint}
	startProducer := func(spec runSpec) (Process, []string, error) {
		args := append(buildCodecArgs(spec),
			"-bsf:v", "h264_mp4toannexb", "-streamid", fmt.Sprintf("0:%d", archiveVideoPID),
			"-muxdelay", "0", "-f", "mpegts", "pipe:1")
		diagnostics := newTailBuffer(24)
		lines := &lineWriter{fn: func(line string) {
			diagnostics.add(line)
			stderr.fn(line)
		}}
		proc, err := startHardwareCommand(ctx, m.runner, Command{Path: ffmpeg, Args: args, Dir: dir, Stdout: filter,
			hardwareLoad: spec.hardwareLoad(), hardwareOwner: spec.hardwareOwner, hardwareDevice: spec.Accel.Device, hardwareTry: true,
			hardwareRejectedParameters: func() bool {
				lines.Flush()
				return hasHardwareDecode(args) && unsupportedHardwareDecode(diagnostics.String())
			},
			Stderr: lines, Background: true})
		return proc, args, err
	}
	producer, producerArgs, err := startProducer(spec)
	if errors.Is(err, errVAAPIUHDDecodeBusy) {
		spec.SoftwareDecode = true
		producer, producerArgs, err = startProducer(spec)
	}
	if err != nil {
		relay.close()
		muxer.Stop()
		if producer != nil {
			producer.Stop()
		}
		return nil, producerArgs, fmt.Errorf("start archive remuxer: %w", err)
	}
	p := &archiveProcess{Process: muxer, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		select {
		case <-producer.Done():
			relay.close()
			<-muxer.Done()
		case <-muxer.Done():
			relay.close()
			producer.Stop()
		}
		p.err = errors.Join(producer.Err(), muxer.Err())
		if p.err == nil && len(filter.buf) != 0 {
			p.err = errors.New("partial archive TS packet")
		}
	}()
	return p, producerArgs, nil
}

type archiveProcess struct {
	Process
	done chan struct{}
	err  error
}

func (p *archiveProcess) Done() <-chan struct{} { return p.done }
func (p *archiveProcess) Stop()                 { p.Process.Stop(); <-p.done }
func (p *archiveProcess) Err() error            { <-p.done; return p.err }
