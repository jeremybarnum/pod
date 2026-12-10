package bluetooth

import (
	"encoding/hex"
	"fmt"
	"sync"

	"github.com/paypal/gatt"
	"github.com/paypal/gatt/linux/cmd"
	log "github.com/sirupsen/logrus"
)

// gattRadio serves the pod from a Linux Bluetooth adapter.
type gattRadio struct {
	device  gatt.Device
	central gatt.Central

	advertMtx sync.Mutex
	podId     []byte
	state     AdvertState

	cmdNotifier    gatt.Notifier
	cmdNotifierMtx sync.Mutex

	dataNotifier    gatt.Notifier
	dataNotifierMtx sync.Mutex
}

var DefaultServerOptions = []gatt.Option{
	gatt.LnxMaxConnections(1),
	gatt.LnxDeviceID(-1, true),
	gatt.LnxSetAdvertisingParameters(&cmd.LESetAdvertisingParameters{
		AdvertisingIntervalMin: 0x00f4,
		AdvertisingIntervalMax: 0x00f4,
		AdvertisingChannelMap:  0x7,
	}),
}

// NewGattRadio serves the pod from the first Bluetooth adapter.
func NewGattRadio(b *Ble, podId []byte) (Radio, error) {
	d, err := gatt.NewDevice(DefaultServerOptions...)
	if err != nil {
		log.Fatalf("pkg bluetooth; failed to open device, err: %s", err)
	}
	r := &gattRadio{device: d, podId: podId}

	d.Handle(
		gatt.CentralConnected(func(c gatt.Central) {
			fmt.Println("pkg bluetooth; ** New connection from: ", c.ID())
			r.central = c
			b.Connected()
		}),
		gatt.CentralDisconnected(func(c gatt.Central) {
			log.Tracef("pkg bluetooth; ** disconnect: %s", c.ID())
			b.Disconnected()
		}),
	)

	// A mandatory handler for monitoring device state.
	onStateChanged := func(d gatt.Device, s gatt.State) {
		fmt.Printf("state: %s\n", s)
		switch s {
		case gatt.StatePoweredOn:
			var serviceUUID = gatt.MustParseUUID("1a7e-4024-e3ed-4464-8b7e-751e03d0dc5f")
			var cmdCharUUID = gatt.MustParseUUID("1a7e-2441-e3ed-4464-8b7e-751e03d0dc5f")
			var dataCharUUID = gatt.MustParseUUID("1a7e-2442-e3ed-4464-8b7e-751e03d0dc5f")

			s := gatt.NewService(serviceUUID)

			cmdCharacteristic := s.AddCharacteristic(cmdCharUUID)
			cmdCharacteristic.HandleWriteFunc(
				func(r gatt.Request, data []byte) (status byte) {
					log.Tracef("received CMD,  %x", data)
					b.CmdWritten(data)
					return 0
				})

			cmdCharacteristic.HandleNotifyFunc(
				func(req gatt.Request, n gatt.Notifier) {
					r.cmdNotifierMtx.Lock()
					r.cmdNotifier = n
					r.cmdNotifierMtx.Unlock()
					log.Infof("pkg bluetooth; handling CMD notifications on new connection from:  %s", req.Central.ID())
				})

			dataCharacteristic := s.AddCharacteristic(dataCharUUID)
			dataCharacteristic.HandleNotifyFunc(
				func(req gatt.Request, n gatt.Notifier) {
					r.dataNotifierMtx.Lock()
					r.dataNotifier = n
					r.dataNotifierMtx.Unlock()
					log.Infof("pkg bluetooth; handling DATA notifications on new connection from: %s", req.Central.ID())
					log.Infof("     *** OK to send commands from the phone app ***")
				})

			dataCharacteristic.HandleWriteFunc(
				func(r gatt.Request, data []byte) (status byte) {
					log.Tracef("pkg bluetooth; received DATA,%x, -- %d", data, len(data))
					b.DataWritten(data)
					return 0
				})

			err = d.AddService(s)
			if err != nil {
				log.Fatalf("pkg bluetooth; could not add service: %s", err)
			}

			if err := r.advertise(); err != nil {
				log.Fatalf("pkg bluetooth; could not advertise: %s", err)
			}
		default:
		}
	}
	err = d.Init(onStateChanged)
	if err != nil {
		log.Fatalf("pkg bluetooth; could not init bluetooth: %s", err)
	}
	return r, nil
}

// insuletCompanyID is the Bluetooth company ID a real DASH pod puts on its manufacturer data.
const insuletCompanyID = 0x0360

func (r *gattRadio) advertise() error {
	r.advertMtx.Lock()
	podId, state := r.podId, r.state
	r.advertMtx.Unlock()
	var uuids []gatt.UUID
	for _, u := range AdvertisedServices(podId, state) {
		uuids = append(uuids, gatt.UUID16(u))
	}
	// The flags and the nine service UUIDs fill the advertisement (23 of 31 bytes), so the
	// manufacturer data, which carries the status word OmnipodKit reads a fault from, goes in the
	// scan response (27 bytes). That leaves no room for the name there: the pod's name is served
	// over GATT once connected. Real pods use Insulet's company ID; Apple's (as in the Simulator's
	// copy) would make iOS treat the data as an iBeacon and hide it.
	adv := &gatt.AdvPacket{}
	adv.AppendFlags(0x02 | 0x04) // LE general discoverable, BR/EDR not supported
	adv.AppendUUIDFit(uuids)
	scan := &gatt.AdvPacket{}
	scan.AppendManufacturerData(insuletCompanyID, state.ManufacturerData()[2:])
	if err := r.device.Option(gatt.LnxSetScanResponseData(&cmd.LESetScanResponseData{
		ScanResponseDataLength: uint8(scan.Len()),
		ScanResponseData:       scan.Bytes(),
	})); err != nil {
		return err
	}
	// paypal/gatt's Advertise ends with LE Set Advertising Enable, which Bluetooth 4.0 chips refuse
	// with Command Disallowed (HCI 0x200a -> 0x0C) while advertising is already on: switch it off
	// first. While a phone is connected the chip is not advertising and gatt skips the enable; the
	// new data goes on the air at the disconnect.
	if err := r.device.StopAdvertising(); err != nil {
		log.Tracef("pkg bluetooth; stop advertising before a change: %s", err)
	}
	return r.device.Advertise(adv)
}

// Advertise updates the advertisement with the pod id.
func (r *gattRadio) Advertise(podId []byte) error {
	r.advertMtx.Lock()
	r.podId = podId
	r.advertMtx.Unlock()
	err := r.advertise()
	if err != nil {
		log.Infof("pkg bluetooth; could not re-advertise: %s", err)
	}
	return err
}

func (r *gattRadio) AdvertiseState(state AdvertState) error {
	r.advertMtx.Lock()
	changed := r.state != state
	r.state = state
	r.advertMtx.Unlock()
	if !changed {
		return nil
	}
	log.Infof("pkg bluetooth; advertising status %04X (fault 0x%02x, alerts 0x%02x)", state.status(), state.Fault, state.Alerts)
	err := r.advertise()
	if err != nil {
		log.Infof("pkg bluetooth; could not re-advertise: %s", err)
	}
	return err
}

func (r *gattRadio) NotifyCmd(packet Packet) error {
	r.cmdNotifierMtx.Lock()
	defer r.cmdNotifierMtx.Unlock()
	if r.cmdNotifier.Done() {
		log.Fatalf("pkg bluetooth; CMD closed")
	}
	ret, err := r.cmdNotifier.Write(packet)
	log.Tracef("pkg bluetooth; CMD notification return: %d/%s", ret, hex.EncodeToString(packet))
	if err != nil {
		log.Fatalf("pkg bluetooth; error writing CMD: %s", err)
	}
	return nil
}

func (r *gattRadio) NotifyData(packet Packet) error {
	r.dataNotifierMtx.Lock()
	defer r.dataNotifierMtx.Unlock()
	if r.dataNotifier.Done() {
		log.Fatalf("pkg bluetooth; DATA closed")
	}
	ret, err := r.dataNotifier.Write(packet)
	log.Tracef("pkg bluetooth; DATA notification return: %d/%s", ret, hex.EncodeToString(packet))
	if err != nil {
		log.Fatalf("pkg bluetooth; error writing DATA: %s ", err)
	}
	return nil
}

func (r *gattRadio) Disconnect() {
	r.central.Close()
}
