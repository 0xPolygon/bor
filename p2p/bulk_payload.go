package p2p

import "time"

const bulkPayloadChunkSize = 128 * 1024

// Only a full chunk earns more time. Cap total duration as well, allowing
// large witness pages to cross a 1 Mbit/s link with transport overhead.
type bulkPayloadDeadline struct {
	limit    time.Time
	progress int
}

func (d *bulkPayloadDeadline) refresh(set func(time.Time) error, size uint32, timeout time.Duration) error {
	if !d.limit.IsZero() && d.progress < bulkPayloadChunkSize {
		return nil
	}
	now := time.Now()
	deadline := now.Add(timeout)
	if d.limit.IsZero() {
		d.limit = deadline.Add(time.Duration(size) * time.Second / (96 * 1024))
	}
	if deadline.After(d.limit) {
		deadline = d.limit
	}
	if err := set(deadline); err != nil {
		d.limit = time.Time{}
		return err
	}
	d.progress = 0
	return nil
}

type bulkPayloadReader struct {
	stream   bulkFrameStream
	size     uint32
	deadline bulkPayloadDeadline
}

func (p *bulkPayloadReader) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	if err := p.deadline.refresh(p.stream.SetReadDeadline, p.size, bulkMessageReadTimeout); err != nil {
		return 0, err
	}
	n, err := p.stream.Read(buf)
	p.deadline.progress += n
	return n, err
}

type bulkPayloadWriter struct {
	stream   bulkFrameStream
	size     uint32
	deadline bulkPayloadDeadline
}

func (p *bulkPayloadWriter) Write(buf []byte) (int, error) {
	if err := p.deadline.refresh(p.stream.SetWriteDeadline, p.size, bulkMessageWriteTimeout); err != nil {
		return 0, err
	}
	n, err := p.stream.Write(buf)
	p.deadline.progress += n
	return n, err
}
