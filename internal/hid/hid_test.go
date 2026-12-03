package hid

import (
	"bytes"
	"testing"
)

func TestOutputReportForCreatorMicro2(t *testing.T) {
	usb := make([]byte, 63)
	copy(usb, []byte{2, 3, 'a', 'b', 'c'})
	got := outputReport(CreatorMicro2ProductID, TransportUSB, usb)
	if want := append([]byte{ReportID}, usb...); !bytes.Equal(got, want) {
		t.Fatalf("Creator Micro 2 USB report = %v, want %v", got, want)
	}
	ble := make([]byte, 64)
	copy(ble, []byte{ReportID, 2, 1, 'a'})
	if got := outputReport(CreatorMicro2ProductID, TransportBLE, ble); !bytes.Equal(got, ble) {
		t.Fatalf("Creator Micro 2 BLE report changed: %v", got)
	}
}

func TestOutputReportForCodexMicro(t *testing.T) {
	usb := make([]byte, 63)
	copy(usb, []byte{2, 1, 'a'})
	if got := outputReport(CodexMicroProductID, TransportUSB, usb); !bytes.Equal(got, usb) {
		t.Fatalf("Codex Micro USB report changed: %v", got)
	}
	ble := make([]byte, 64)
	copy(ble, []byte{ReportID, 2, 1, 'a'})
	if got := outputReport(CodexMicroProductID, TransportBLE, ble); !bytes.Equal(got, ble) {
		t.Fatalf("Codex Micro BLE report changed: %v", got)
	}
}
