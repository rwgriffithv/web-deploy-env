package session

import "github.com/rwgriffithv/web-deploy-env/speech-server/internal/recognizer"

// asrStream is the subset of *recognizer.ASRStream the session loop uses. The
// interface keeps the loop testable with fakes and documents exactly which
// engine operations a session owns.
type asrStream interface {
	AcceptWaveform(samples []float32) error
	Decode() string
	IsEndpoint() bool
	Reset()
	Close()
}

// kwsStream is the subset of *recognizer.KWSStream the session loop uses.
type kwsStream interface {
	AcceptWaveform(samples []float32) error
	Decode() (string, bool)
	Reset()
	Close()
}

// streamFactory creates the one active engine stream. Production uses
// recognizerFactory around the shared *recognizer.Engine; tests substitute a
// fake through the unexported Options.factory field.
type streamFactory interface {
	newASR() (asrStream, error)
	newKWS(compiledKeywords string) (kwsStream, error)
}

// recognizerFactory adapts the shared sherpa engine to streamFactory.
type recognizerFactory struct{ engine *recognizer.Engine }

func (f recognizerFactory) newASR() (asrStream, error) {
	stream, err := f.engine.NewASRStream()
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (f recognizerFactory) newKWS(compiledKeywords string) (kwsStream, error) {
	stream, err := f.engine.NewKWSStream(compiledKeywords)
	if err != nil {
		return nil, err
	}
	return stream, nil
}
