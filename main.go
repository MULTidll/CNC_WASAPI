package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/moutend/go-wca/pkg/wca"
)

type wavHeader struct {
	ChunkID       [4]byte
	ChunkSize     uint32
	Format        [4]byte
	Subchunk1ID   [4]byte
	Subchunk1Size uint32
	AudioFormat   uint16
	NumChannels   uint16
	SampleRate    uint32
	ByteRate      uint32
	BlockAlign    uint16
	BitsPerSample uint16
	Subchunk2ID   [4]byte
	Subchunk2Size uint32
}

func buildWavHeader(channels uint16, sampleRate uint32, bitsPerSample uint16, dataSize uint32) wavHeader {
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := sampleRate * uint32(blockAlign)
	return wavHeader{
		ChunkID:       [4]byte{'R', 'I', 'F', 'F'},
		ChunkSize:     36 + dataSize,
		Format:        [4]byte{'W', 'A', 'V', 'E'},
		Subchunk1ID:   [4]byte{'f', 'm', 't', ' '},
		Subchunk1Size: 16,
		AudioFormat:   1,
		NumChannels:   channels,
		SampleRate:    sampleRate,
		ByteRate:      byteRate,
		BlockAlign:    blockAlign,
		BitsPerSample: bitsPerSample,
		Subchunk2ID:   [4]byte{'d', 'a', 't', 'a'},
		Subchunk2Size: dataSize,
	}
}

func writeWav(filename string, channels uint16, sampleRate uint32, bitsPerSample uint16, data []byte) error {
	f, err := os.Create(filename)
	if err != nil {
		return err
	}
	defer f.Close()

	header := buildWavHeader(channels, sampleRate, bitsPerSample, uint32(len(data)))
	if err := binary.Write(f, binary.LittleEndian, header); err != nil {
		return err
	}
	_, err = f.Write(data)
	return err
}

func main() {
	var outputFile string
	var durationSec int

	flag.StringVar(&outputFile, "o", "capture.wav", "")
	flag.IntVar(&durationSec, "d", 10, "")
	flag.Parse()

	if outputFile == "" {
		fmt.Fprintln(os.Stderr, "output file required")
		os.Exit(1)
	}

	duration := time.Duration(durationSec) * time.Second

	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, os.Interrupt)
	ctx, cancel := context.WithCancel(context.Background())

	go func() {
		select {
		case <-signalChan:
			cancel()
		case <-ctx.Done():
		}
	}()

	channels, sampleRate, bitsPerSample, data, err := loopbackCapture(ctx, duration)
	if err != nil {
		fmt.Fprintf(os.Stderr, "capture failed: %v\n", err)
		os.Exit(1)
	}

	cancel()

	if err := writeWav(outputFile, channels, sampleRate, bitsPerSample, data); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write wav: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("saved %s (%d bytes, %.1fs)\n", outputFile, len(data),
		float64(len(data))/float64(sampleRate)/float64(channels)/float64(bitsPerSample/8))
}

func loopbackCapture(ctx context.Context, duration time.Duration) (channels uint16, sampleRate uint32, bitsPerSample uint16, audioData []byte, err error) {
	if err = ole.CoInitializeEx(0, ole.COINIT_APARTMENTTHREADED); err != nil {
		return
	}
	defer ole.CoUninitialize()

	var enumerator *wca.IMMDeviceEnumerator
	if err = wca.CoCreateInstance(wca.CLSID_MMDeviceEnumerator, 0, wca.CLSCTX_ALL, wca.IID_IMMDeviceEnumerator, &enumerator); err != nil {
		return
	}
	defer enumerator.Release()

	var device *wca.IMMDevice
	if err = enumerator.GetDefaultAudioEndpoint(wca.ERender, wca.EConsole, &device); err != nil {
		return
	}
	defer device.Release()

	var propertyStore *wca.IPropertyStore
	if err = device.OpenPropertyStore(wca.STGM_READ, &propertyStore); err != nil {
		return
	}
	defer propertyStore.Release()

	var pv wca.PROPVARIANT
	if err = propertyStore.GetValue(&wca.PKEY_Device_FriendlyName, &pv); err != nil {
		return
	}
	fmt.Printf("device: %s\n", pv.String())

	var audioClient *wca.IAudioClient
	if err = device.Activate(wca.IID_IAudioClient, wca.CLSCTX_ALL, nil, &audioClient); err != nil {
		return
	}
	defer audioClient.Release()

	var wfx *wca.WAVEFORMATEX
	if err = audioClient.GetMixFormat(&wfx); err != nil {
		return
	}
	defer ole.CoTaskMemFree(uintptr(unsafe.Pointer(wfx)))

	wfx.WFormatTag = 1
	wfx.NBlockAlign = (wfx.WBitsPerSample / 8) * wfx.NChannels
	wfx.NAvgBytesPerSec = wfx.NSamplesPerSec * uint32(wfx.NBlockAlign)
	wfx.CbSize = 0

	channels = wfx.NChannels
	sampleRate = wfx.NSamplesPerSec
	bitsPerSample = wfx.WBitsPerSample

	fmt.Printf("format: PCM %dbit %dHz %dch\n", wfx.WBitsPerSample, wfx.NSamplesPerSec, wfx.NChannels)

	var defaultPeriod wca.REFERENCE_TIME
	var minimumPeriod wca.REFERENCE_TIME
	if err = audioClient.GetDevicePeriod(&defaultPeriod, &minimumPeriod); err != nil {
		return
	}
	latency := time.Duration(int(defaultPeriod) * 100)

	if err = audioClient.Initialize(wca.AUDCLNT_SHAREMODE_SHARED, wca.AUDCLNT_STREAMFLAGS_LOOPBACK, wca.REFERENCE_TIME(400*10000), 0, wfx, nil); err != nil {
		return
	}

	var bufferFrameSize uint32
	if err = audioClient.GetBufferSize(&bufferFrameSize); err != nil {
		return
	}

	var captureClient *wca.IAudioCaptureClient
	if err = audioClient.GetService(wca.IID_IAudioCaptureClient, &captureClient); err != nil {
		return
	}
	defer captureClient.Release()

	if err = audioClient.Start(); err != nil {
		return
	}

	fmt.Printf("capturing loopback audio for %v...\n", duration)

	time.Sleep(latency)

	var output bytes.Buffer
	var offset int
	var isCapturing bool = true
	var data *byte
	var b *byte
	var availableFrameSize uint32
	var flags uint32
	var devicePosition uint64
	var qcpPosition uint64

	for {
		if !isCapturing {
			break
		}
		select {
		case <-ctx.Done():
			isCapturing = false
			break
		default:
			elapsed := time.Duration(float64(offset) / float64(wfx.WBitsPerSample/8) / float64(wfx.NChannels) / float64(wfx.NSamplesPerSec) * float64(time.Second))
			if duration > 0 && elapsed > duration {
				isCapturing = false
				break
			}

			if err = captureClient.GetBuffer(&data, &availableFrameSize, &flags, &devicePosition, &qcpPosition); err != nil {
				continue
			}
			if availableFrameSize == 0 {
				continue
			}

			start := unsafe.Pointer(data)
			lim := int(availableFrameSize) * int(wfx.NBlockAlign)
			buf := make([]byte, lim)

			for n := 0; n < lim; n++ {
				b = (*byte)(unsafe.Pointer(uintptr(start) + uintptr(n)))
				buf[n] = *b
			}

			offset += lim

			io.Copy(&output, bytes.NewReader(buf))

			if err = captureClient.ReleaseBuffer(availableFrameSize); err != nil {
				return
			}
			time.Sleep(latency / 2)
		}
	}

	audioData = make([]byte, output.Len())
	io.Copy(io.Discard, io.TeeReader(&output, bytes.NewBuffer(audioData)))

	fmt.Println("capture complete")
	if err = audioClient.Stop(); err != nil {
		return
	}
	return
}
