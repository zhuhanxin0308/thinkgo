package http

import (
	"errors"
	"io"
	"iter"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/httpheader"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/httpwriter"
)

// ErrLateResponseDigest 表示动态编码已提交，业务才首次声明原字节的摘要。
var ErrLateResponseDigest = errors.New("动态编码已提交，无法发送未预告的原表示摘要")

// responseFieldValues 读取业务直接赋值的同名字段，只检查协商条件，不改动原头。
func responseFieldValues(header http.Header, field string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for name, values := range header {
			if strings.EqualFold(name, field) {
				for _, value := range values {
					if !yield(value) {
						return
					}
				}
			}
		}
	}
}

// checkedBodyWriter 防止编码器把无错误的下游短写当作完整输出。
type checkedBodyWriter struct{ io.Writer }

// 实体长度属于实际发往客户端的编码。框架请求的所有包装器共享物理写入层的余量。
type fixedLengthBodyWriter struct {
	io.Writer
	remaining int64
}

func (w *fixedLengthBodyWriter) Write(body []byte) (int, error) {
	if int64(len(body)) > w.remaining {
		return 0, httpwriter.RefuseWrite(http.ErrContentLength)
	}
	n, err := w.Writer.Write(body)
	w.remaining -= int64(n)
	return n, err
}

type bodylessWriter struct{ io.Writer }

func (w bodylessWriter) Write(body []byte) (int, error) {
	if len(body) > 0 {
		return 0, httpwriter.RefuseWrite(http.ErrBodyNotAllowed)
	}
	n, err := w.Writer.Write(body)
	if err == http.ErrBodyNotAllowed {
		err = httpwriter.RefuseWrite(err)
	}
	return n, err
}

// 使用提交钩子和编码协商之后的最终头。无实体状态优先，传输编码由底层负责分帧。
func framedBodyWriter(writer http.ResponseWriter, status int) io.Writer {
	if status < http.StatusOK || status == http.StatusNoContent || status == http.StatusNotModified {
		return bodylessWriter{writer}
	}
	header := writer.Header()
	if value := header.Get("Content-Length"); value != "" && header.Get("Transfer-Encoding") == "" {
		if length, err := strconv.ParseUint(value, 10, 63); err == nil {
			return &fixedLengthBodyWriter{writer, int64(length)}
		}
	}
	return writer
}

func (w checkedBodyWriter) Write(body []byte) (int, error) {
	n, err := w.Writer.Write(body)
	if err == nil && n != len(body) {
		err = io.ErrShortWrite
	}
	return n, err
}

func (w *CompressionResponseWriter) writeBody(body []byte) (int, error) {
	n, err := checkedBodyWriter{w.Writer}.Write(body)
	w.recordBodyError(err)
	return n, err
}

func (w *CompressionResponseWriter) recordBodyError(err error) {
	if err == nil || httpwriter.IsHandledCommit(err, false) {
		return
	}
	w.recordTransportError(err)
}

// 处理器可以自行关闭公开写入器，已提交响应的首次传输失败仍必须由宿主收尾时中止。
func (w *CompressionResponseWriter) recordTransportError(err error) {
	w.compressionErr = errors.Join(w.compressionErr, err)
	tracker := w.bodyPolicy
	// 内层可能只接受到缓冲区；显式回滚或替代失败页才结束本次实体的错误归属。
	if tracker != nil && (tracker.state == responseStateOpen || tracker.state == responseStateFinalCommitted) && tracker.transportErr == nil {
		tracker.transportErr = err
	}
}

func (w *CompressionResponseWriter) commitInProgress() bool {
	return w.bodyPolicy != nil && w.bodyPolicy.state == responseStatePreparing
}

// 同级包装器找不到已实际提交的编码器，不能把普通实体插入同一传输。
func (w *CompressionResponseWriter) forwardingError() error {
	owner := w
	for owner.inner != nil {
		owner = owner.inner
		if owner.closed {
			return errors.Join(httpwriter.RefuseWrite(io.ErrClosedPipe), owner.compressionErr)
		}
	}
	if tracker := owner.bodyPolicy; tracker != nil && tracker.representation != nil && tracker.representation != owner {
		return httpwriter.RefuseWrite(ErrResponseBoundaryCrossed)
	}
	return nil
}

func (w *CompressionResponseWriter) checkWritable() error {
	if w.commitInProgress() {
		return ErrResponseBoundaryCrossed
	}
	if w.closed {
		if err := w.checkLateDigest(); err != nil {
			return errors.Join(io.ErrClosedPipe, err)
		}
		return errors.Join(httpwriter.RefuseWrite(io.ErrClosedPipe), w.compressionErr)
	}
	if err := w.forwardingError(); err != nil {
		if lateErr := w.checkLateDigest(); lateErr != nil {
			return errors.Join(err, lateErr)
		}
		return err
	}
	return w.checkLateDigest()
}

func (w *CompressionResponseWriter) checkLateDigest() error {
	if w.inner != nil {
		if err := w.inner.checkLateDigest(); err != nil {
			return err
		}
	}
	if errors.Is(w.compressionErr, ErrLateResponseDigest) {
		httpheader.RemoveRepresentationValidators(w.Header())
		return w.compressionErr
	}
	// 编码流已关闭时，宿主仍可接收尾字段，归还压缩器不等于 HTTP 传输结束。
	if !w.encoded || !httpheader.HasDigest(w.Header()) {
		return nil
	}
	// 已提交的编码头无法撤回，编码器不得再向传输层补写尾部。
	httpheader.RemoveRepresentationValidators(w.Header())
	w.compressionErr = errors.Join(w.compressionErr, ErrLateResponseDigest)
	if w.bodyPolicy != nil {
		w.bodyPolicy.transportErr = errors.Join(w.bodyPolicy.transportErr, ErrLateResponseDigest)
	} else if err := expireResponseWrites(w.ResponseWriter); err != nil && !httpwriter.IsOnlyUnsupported(err) {
		w.compressionErr = errors.Join(w.compressionErr, err)
	}
	w.Abort()
	return w.compressionErr
}

// 独立 net/http 写入器没有框架收尾回调。到期写截止时间阻止 HTTP/1 结束块并重置 HTTP/2 流。
func expireResponseWrites(writer http.ResponseWriter) error {
	for range maxWriterObservationLayers {
		switch current := writer.(type) {
		case interface{ SetWriteDeadline(time.Time) error }:
			// HTTP/2 只在截止时间严格早于当前时钟时同步重置流；零值会解除截止时间。
			return current.SetWriteDeadline(time.Unix(0, 0))
		case interface{ Unwrap() http.ResponseWriter }:
			writer = current.Unwrap()
		default:
			return http.ErrNotSupported
		}
	}
	return http.ErrNotSupported
}

// 公开压缩器可以先于宿主关闭。宿主在正常结束传输前最后一次核对原写入器的尾字段。
func (w *statusTrackingResponseWriter) finalTransportError() error {
	if response := w.representation; response != nil {
		if response.rejected {
			httpheader.RemoveRepresentationValidators(response.Header())
		} else if err := response.checkLateDigest(); err != nil {
			return errors.Join(w.transportErr, err)
		}
	}
	if length, ok := w.body.(*fixedLengthBodyWriter); ok && length.remaining > 0 {
		return errors.Join(w.transportErr, io.ErrUnexpectedEOF)
	}
	return w.transportErr
}
