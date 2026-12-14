// speakerd is a simulated-only development foundation, not speaker firmware.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"speakerplatform/internal/aes67"
	"speakerplatform/internal/airplay"
	"speakerplatform/internal/announcement"
	"speakerplatform/internal/bluetooth"
	"speakerplatform/internal/cast"
	"speakerplatform/internal/control"
	"speakerplatform/internal/discovery"
	"speakerplatform/internal/httpapi"
	"speakerplatform/internal/indicator"
	"speakerplatform/internal/legacyserver"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/pairingapi"
	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/source"
	"speakerplatform/internal/spotify"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:0", "explicit loopback address; 0 selects a free port")
	discoverListen := flag.String("discover-listen", "", "optional loopback UDP address (e.g. 127.0.0.1:0) to serve DNS-SD _lithe-ctrl._tcp.local. queries in -pairing mode")
	legacyListen := flag.String("legacy-listen", "", "optional loopback TCP address for the legacy Lithe compatibility proxy")
	airplayListen := flag.String("airplay-listen", "", "optional IPC address (e.g. 127.0.0.1:0 or /tmp/sps-native/control.sock) to serve AirPlay 2 receiver bridge")
	castListen := flag.String("cast-listen", "", "optional IPC address (e.g. 127.0.0.1:0 or /tmp/cast-native.sock) to accept Google Cast S16LE PCM streams")
	spotifyListen := flag.String("spotify-listen", "", "optional IPC address (e.g. 127.0.0.1:0 or /tmp/spotify-native.sock) to accept Spotify Connect (librespot) S16LE PCM streams")
	aes67Listen := flag.String("aes67-listen", "", "optional UDP address (e.g. 127.0.0.1:0 or 0.0.0.0:5004) to accept uncompressed AES67 L16/L24 RTP intercom streams")
	sinkMode := flag.String("sink-mode", "discard", "PCM sink mode: discard (non-retaining default), capture (bounded retaining driver), or alsa (hardware/lab ALSA adapter)")
	pcmDevice := flag.String("pcm-device", "", "ALSA PCM device identifier when -sink-mode=alsa (e.g. hw:0,0 or lab-file)")
	pcmAdapter := flag.String("pcm-adapter", "/bin/pcm-alsa-hw", "path to the compiled ALSA PCM adapter executable when -sink-mode=alsa")
	pcmTimed := flag.Bool("pcm-timed", false, "enable scheduled PCM v2 timed writes with bounded rate correction when -sink-mode=alsa")
	simulateSources := flag.Bool("simulate-sources", false, "enable a source-ownership model only; no receiver, audio or hardware")
	bridgeMode := flag.String("bridge-mode", "none", "bridge mode: none, inner, outer, stock-mcu (in-memory), or uart (physical /dev/ttyS0)")
	uartDevice := flag.String("uart-device", "/dev/ttyS0", "Linux UART device path when -bridge-mode=uart")
	pairingMode := flag.Bool("pairing", false, "serve the loopback TLS 1.3 pairing endpoint instead of the development bearer token")
	allowLAN := flag.Bool("allow-lan", false, "allow binding an explicit private IP in -pairing TLS 1.3 mode")
	device := flag.String("device", "speaker-dev", "device identifier used by the pairing identity and proof transcript")
	storePath := flag.String("store", "", "absolute path for the pairing store; it contains a private key")
	preemptAirPlay := flag.String("preempt-airplay", "", "notify running speakerd of AirPlay state (start|stop) and exit")
	flag.Parse()
	if *preemptAirPlay != "" {
		os.Exit(runPreemptAirPlayClient(*preemptAirPlay))
	}
	if *allowLAN {
		if !*pairingMode {
			fmt.Fprintln(os.Stderr, "-allow-lan requires -pairing")
			os.Exit(2)
		}
		if err := httpapi.ValidateLANListen(*listen); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	} else if err := httpapi.ValidateListen(*listen); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if *discoverListen != "" && !*pairingMode {
		fmt.Fprintln(os.Stderr, "-discover-listen requires -pairing")
		os.Exit(2)
	}
	if *legacyListen != "" {
		if err := httpapi.ValidateListen(*legacyListen); err != nil {
			fmt.Fprintln(os.Stderr, "-legacy-listen:", err)
			os.Exit(2)
		}
	}
	backend, err := selectBackend(*bridgeMode, *uartDevice)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if closer, ok := backend.(interface{ Close() error }); ok {
		defer closer.Close()
	}

	var sourceRunner *source.Runner
	var playbackCtrl *playback.Controller
	var announceProd *announcement.Producer
	var castProd *cast.Producer
	var spotifyProd *spotify.Producer
	var aes67Prod *aes67.Producer
	var castLn net.Listener
	var spotifyLn net.Listener
	var aes67Conn net.PacketConn
	var apSvc *airplay.Service
	var a2dpProd *bluetooth.A2DPProducer
	var pcmDone <-chan struct{}
	var enginePtr atomic.Pointer[control.Engine]
	var policyPtr atomic.Pointer[daemonPolicyAdapter]
	var btRespawnGen atomic.Uint64
	var activeAnnouncementField atomic.Value

	// Playback/source adapters require explicit media IPC or a requested sink.
	// A default management-only RAM trial must retain unobserved ownership.
	if *airplayListen != "" || *castListen != "" || *spotifyListen != "" || *aes67Listen != "" || (*sinkMode != "discard" && *sinkMode != "") {
		format := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}

		// Default to non-retaining discard sink unless capture or explicit ALSA
		// hardware/lab output is requested.
		var sinkDriver pcm.Driver
		switch *sinkMode {
		case "discard", "":
			sinkDriver = pcm.NewDiscardDriver()
		case "capture":
			sinkDriver = pcm.NewNullDriver()
		case "alsa":
			if *pcmDevice == "" {
				fmt.Fprintln(os.Stderr, "-sink-mode=alsa requires -pcm-device (e.g. hw:0,0)")
				os.Exit(2)
			}
			alsaDrv, err := pcm.NewALSADriver(context.Background(), pcm.ALSAConfig{
				Device:        *pcmDevice,
				AdapterBinary: *pcmAdapter,
				AdapterEnv:    []string{"LD_LIBRARY_PATH=/system/chrome/rw/runtime/lib:/lib:/system/lib"},
				Timed:         *pcmTimed,
			})
			if err != nil {
				fmt.Fprintln(os.Stderr, "failed to start ALSA PCM driver:", err)
				os.Exit(1)
			}
			sinkDriver = alsaDrv
		default:
			fmt.Fprintf(os.Stderr, "unsupported -sink-mode %q (want discard, capture, or alsa)\n", *sinkMode)
			os.Exit(2)
		}
		pcmEng, err := pcm.New(sinkDriver, pcm.Limits{OperationTimeout: 2 * time.Second})
		if err != nil {
			fmt.Fprintln(os.Stderr, "failed to create PCM engine:", err)
			os.Exit(1)
		}
		pcmDone = pcmEng.Done()
		defer func() {
			c, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = pcmEng.Close(c)
		}()

		// Instantiate native playback producers for multi-source playback
		castProd, err = cast.NewProducer()
		if err != nil {
			fmt.Fprintln(os.Stderr, "failed to create cast producer:", err)
			os.Exit(1)
		}
		defer castProd.Close()
		spotifyProd, err = spotify.NewProducer()
		if err != nil {
			fmt.Fprintln(os.Stderr, "failed to create spotify producer:", err)
			os.Exit(1)
		}
		defer spotifyProd.Close()
		announceProd, err = announcement.NewProducer()
		if err != nil {
			fmt.Fprintln(os.Stderr, "failed to create announcement producer:", err)
			os.Exit(1)
		}
		aes67Prod, err = aes67.NewProducer()
		if err != nil {
			fmt.Fprintln(os.Stderr, "failed to create aes67 producer:", err)
			os.Exit(1)
		}
		defer aes67Prod.Close()

		announceRegProd := playback.Producer(aes67.NewCompositeAnnouncementProducer(announceProd, aes67Prod))
		announcementRegistration := playback.Registration{Source: source.Announcement, Format: format, Producer: announceRegProd, Scope: "lab_candidate"}
		if output, ok := backend.(interface {
			PrepareAnnouncement(context.Context, int, int) (func() error, error)
		}); ok {
			announcementRegistration.PrepareOutput = func(ctx context.Context, session source.Session) (func() error, error) {
				if pa := policyPtr.Load(); pa != nil && pa.IsHighPriorityActive() {
					return nil, control.ErrHighPriorityActive
				}
				engine := enginePtr.Load()
				if engine == nil {
					return nil, errors.New("announcement settings unavailable")
				}
				settings := engine.Snapshot().Settings
				field := "volume_automation"
				switch {
				case strings.HasPrefix(session.ID, "aes67-ptt-"), session.Owner == "phone_ptt":
					field = "volume_phone_ptt"
				case strings.HasPrefix(session.ID, "aes67-"):
					field = "volume_aes67_mic"
				}
				volume, _ := settings[field].Reported.(int)
				mode, _ := settings["announcement_output"].Reported.(int)
				restore, err := output.PrepareAnnouncement(ctx, mode, volume)
				if err != nil {
					return nil, err
				}
				activeAnnouncementField.Store(field)
				engine.NotifyHardwareAudioChanged()
				return func() error {
					activeAnnouncementField.Store("")
					restoreErr := restore()
					engine.NotifyHardwareAudioChanged()
					return restoreErr
				}, nil
			}
		}

		regs := []playback.Registration{
			{Source: source.Cast, Format: format, Producer: castProd, Scope: "lab_candidate"},
			{Source: source.Spotify, Format: format, Producer: spotifyProd, Scope: "lab_candidate"},
			announcementRegistration,
		}

		if *castListen != "" {
			network := "tcp"
			if strings.HasPrefix(*castListen, "/") || strings.HasPrefix(*castListen, ".") {
				network = "unix"
				_ = os.Remove(*castListen)
			}
			ln, err := net.Listen(network, *castListen)
			if err != nil {
				fmt.Fprintln(os.Stderr, "failed to start cast listener:", err)
				os.Exit(1)
			}
			defer ln.Close()
			castLn = ln
			fmt.Printf("cast receiver IPC listening=%s\n", castLn.Addr())
		}

		if *spotifyListen != "" {
			network := "tcp"
			if strings.HasPrefix(*spotifyListen, "/") || strings.HasPrefix(*spotifyListen, ".") {
				network = "unix"
				_ = os.Remove(*spotifyListen)
			}
			ln, err := net.Listen(network, *spotifyListen)
			if err != nil {
				fmt.Fprintln(os.Stderr, "failed to start spotify listener:", err)
				os.Exit(1)
			}
			defer ln.Close()
			spotifyLn = ln
			fmt.Printf("spotify connect IPC listening=%s\n", spotifyLn.Addr())
		}

		if *aes67Listen != "" {
			pc, err := net.ListenPacket("udp", *aes67Listen)
			if err != nil {
				fmt.Fprintln(os.Stderr, "failed to start aes67 UDP listener:", err)
				os.Exit(1)
			}
			if uc, ok := pc.(*net.UDPConn); ok {
				_ = uc.SetReadBuffer(262144)
			}
			defer pc.Close()
			aes67Conn = pc
			fmt.Printf("aes67 RTP listener=%s\n", aes67Conn.LocalAddr())
		}

		if *airplayListen != "" {
			network := "tcp"
			if strings.HasPrefix(*airplayListen, "/") || strings.HasPrefix(*airplayListen, ".") {
				network = "unix"
				_ = os.Remove(*airplayListen)
			}
			apLn, err := net.Listen(network, *airplayListen)
			if err != nil {
				fmt.Fprintln(os.Stderr, "failed to start airplay listener:", err)
				os.Exit(1)
			}
			defer apLn.Close()

			cfg := airplay.ServiceConfig{
				DeviceName:     *device,
				AirPlayPort:    7000,
				Format:         format,
				Scheduled:      *sinkMode == "alsa" && *pcmTimed,
				StartupSilence: *sinkMode == "alsa" && *pcmTimed,
			}
			svc, err := airplay.NewService(apLn, cfg, nil)
			if err != nil {
				fmt.Fprintln(os.Stderr, "failed to create airplay service:", err)
				os.Exit(1)
			}
			defer svc.Close()
			apSvc = svc

			regs = append(regs, playback.Registration{
				Source:   source.AirPlay,
				Format:   format,
				Producer: apSvc,
				Scope:    "lab_candidate",
			})
			fmt.Printf("airplay 2 receiver IPC listening=%s\n", apLn.Addr())
		}

		if runtime.GOOS == "linux" && *sinkMode == "alsa" {
			var btErr error
			a2dpProd, btErr = bluetooth.NewA2DPProducer(func(streaming bool, codec bluetooth.CodecType) {
				const disabledFlag = "/system/chrome/rw/airplay_disabled"
				if streaming {
					if pa := policyPtr.Load(); pa != nil && pa.IsHighPriorityActive() {
						fmt.Fprintln(os.Stderr, "bluetooth A2DP stream blocked by high-priority playback")
						if sink := pa.btSink.Load(); sink != nil {
							sink.SuspendActiveStream()
						}
						if pa.a2dp != nil {
							pa.a2dp.ForceStop()
						}
						return
					}
					gen := btRespawnGen.Add(1)
					fmt.Printf("bluetooth A2DP stream started (codec=%s)\n", codec)
					stopCastShell()
					stopShairportSyncAndWait(500 * time.Millisecond)
					if pa := policyPtr.Load(); pa != nil {
						pa.airplayActive.Store(false)
					}
					if eng := enginePtr.Load(); eng != nil {
						go func() {
							src := "bluetooth"
							if _, err := eng.SetHardwareAudio(nil, nil, &src); err != nil {
								fmt.Fprintf(os.Stderr, "bluetooth hardware source switch warning: %v\n", err)
							}
							if err := eng.WakeHardwareAudio(); err != nil {
								fmt.Fprintf(os.Stderr, "bluetooth hardware wake warning: %v\n", err)
							}
						}()
					}
					// Keep shairport-sync available idle on Wi-Fi (it only opens hw:0,0
					// when an AirPlay client actually begins playback) so AirPlay stays
					// discoverable and can preempt Bluetooth via sessioncontrol hooks.
					go func(myGen uint64) {
						time.Sleep(800 * time.Millisecond)
						if btRespawnGen.Load() != myGen {
							return
						}
						if _, err := os.Stat(disabledFlag); os.IsNotExist(err) {
							startShairportSync()
						}
					}(gen)
					return
				}
				btRespawnGen.Add(1)
				fmt.Printf("bluetooth A2DP stream stopped (codec=%s)\n", codec)
				if _, err := os.Stat(disabledFlag); os.IsNotExist(err) {
					startShairportSync()
				}
				startCastShell()
			})
			if btErr != nil {
				fmt.Fprintln(os.Stderr, "failed to create bluetooth A2DP producer:", btErr)
				os.Exit(1)
			}
			regs = append(regs, playback.Registration{
				Source:   source.Bluetooth,
				Format:   format,
				Producer: a2dpProd,
				Scope:    "lab_candidate",
			})
		}

		ctrl, err := playback.New("boot_"+*device, pcmEng, regs)
		if err != nil {
			fmt.Fprintln(os.Stderr, "failed to create playback controller:", err)
			os.Exit(1)
		}
		playbackCtrl = ctrl
		if a2dpProd != nil {
			a2dpProd.SetController(ctrl)
		}
		recCtx, recCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = ctrl.Reconcile(recCtx, time.Now().Add(2*time.Second))
		recCancel()
		// An announcement that reaches the end of its audio must release output
		// ownership, or the next source is blocked behind a session nobody will
		// stop. ReleaseEnded is the normal verified stop path; the recovery
		// fallback only runs if that could not be established.
		announceProd.SetSessionEndHandler(func(lease source.Ticket, handle playback.Handle) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			deadline := time.Now().Add(5 * time.Second)
			if _, err := ctrl.ReleaseEnded(ctx, lease, handle, deadline); err == nil {
				return
			} else if !errors.Is(err, source.ErrStale) {
				fmt.Fprintf(os.Stderr, "announcement end: verified release failed: %v\n", err)
			}
			if err := ctrl.ObserveLost(lease, handle); err != nil {
				return
			}
			if _, err := ctrl.RecoverOwned(ctx, lease, deadline); err != nil {
				fmt.Fprintf(os.Stderr, "announcement end: recovery did not confirm idle: %v\n", err)
			}
		})
		if apSvc != nil {
			if err := apSvc.Attach(ctrl); err != nil {
				fmt.Fprintln(os.Stderr, "failed to attach controller to airplay service:", err)
				os.Exit(1)
			}
		}
		if castProd != nil {
			castProd.Attach(ctrl)
		}
		if spotifyProd != nil {
			spotifyProd.Attach(ctrl)
		}
		if aes67Prod != nil {
			aes67Prod.Attach(ctrl)
		}
		sourceRunner = ctrl.Runner()
	}

	engine, err := control.NewWithOptions(backend, control.Options{
		QueueDepth:      8,
		SimulateSources: *simulateSources && sourceRunner == nil,
		SourceRunner:    sourceRunner,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer engine.Close()
	enginePtr.Store(engine)
	if annBackend, ok := backend.(interface {
		SetAnnouncementVolumeCallback(func(int))
	}); ok {
		annBackend.SetAnnouncementVolumeCallback(func(vol int) {
			field, _ := activeAnnouncementField.Load().(string)
			if field != "volume_phone_ptt" && field != "volume_aes67_mic" && field != "volume_automation" {
				return
			}
			if eng := enginePtr.Load(); eng != nil {
				_, _, _ = eng.Submit(fmt.Sprintf("ann-vol-%d", time.Now().UnixNano()), field, vol, 2*time.Second)
			}
		})
	}

	if playbackCtrl != nil {
		playbackCtrl.SetAdmissionChecker(engine)
	}
	if announceProd != nil {
		// Notification audio arrives over the control API and is stored by the
		// producer that will actually play it.
		engine.SetAnnouncementAssets(announceProd)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if announceProd != nil || aes67Prod != nil || apSvc != nil || runtime.GOOS == "linux" {
		pa := &daemonPolicyAdapter{
			ctx:      ctx,
			engine:   engine,
			announce: announceProd,
			aes67:    aes67Prod,
			airplay:  apSvc,
			a2dp:     a2dpProd,
		}
		defer pa.WaitBluetoothShutdown(600 * time.Millisecond)
		if runtime.GOOS == "linux" {
			defer stopCastShell()
		}
		policyPtr.Store(pa)
		activePolicyAdapter.Store(pa)
		engine.SetSoftwarePolicyHook(pa)
		if runtime.GOOS == "linux" {
			engine.SetSystemActionHook(pa)
			if err := engine.SetAdminPersistence("/system/chrome/rw/admin-auth.json", pa); err != nil {
				fmt.Fprintf(os.Stderr, "admin persistence setup warning: %v\n", err)
			}
			ensureShairportSessionControl()
			if *sinkMode == "alsa" {
				servePreemptSocket(ctx, pa, &btRespawnGen)
				go airplay.RunMetadataPipeReader(ctx, "/tmp/shairport-sync-metadata", pa.UpdateAirPlayMetadata)
			}
		}
	}

	if pcmDone != nil {
		go func() {
			<-pcmDone
			select {
			case <-ctx.Done():
			default:
				fmt.Fprintln(os.Stderr, "PCM engine closed unexpectedly; exiting for watchdog restart")
				os.Exit(1)
			}
		}()
	}

	if aes67Prod != nil && runtime.GOOS == "linux" {
		aes67Prod.SetOnActive(func(active bool) {
			const pttFlag = "/tmp/ptt_active"
			const disabledFlag = "/system/chrome/rw/airplay_disabled"
			if active {
				if pa := policyPtr.Load(); pa != nil && pa.IsHighPriorityActive() {
					fmt.Fprintln(os.Stderr, "aes67/ptt start ignored while high-priority playback is active")
					return
				}
				_ = os.WriteFile(pttFlag, []byte("1\n"), 0600)
				stopCastShell()
				stopShairportSyncAndWait(600 * time.Millisecond)
				if pa := policyPtr.Load(); pa != nil {
					if sink := pa.btSink.Load(); sink != nil {
						sink.SuspendActiveStream()
					}
					if pa.a2dp != nil {
						pa.a2dp.ForceStop()
					}
				}
				return
			}
			_ = os.Remove(pttFlag)
			if _, err := os.Stat(disabledFlag); os.IsNotExist(err) {
				startShairportSync()
			}
			startCastShell()
		})
	}

	if apSvc != nil {
		go func() {
			if err := apSvc.Serve(ctx); err != nil && !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "airplay service exited:", err)
			}
		}()
	}
	if castProd != nil && castLn != nil {
		go func() {
			if err := castProd.Serve(ctx, castLn); err != nil && !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "cast IPC service exited:", err)
			}
		}()
	}
	if spotifyProd != nil && spotifyLn != nil {
		go func() {
			if err := spotifyProd.Serve(ctx, spotifyLn); err != nil && !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "spotify IPC service exited:", err)
			}
		}()
	}
	if aes67Prod != nil && aes67Conn != nil {
		go func() {
			if err := aes67Prod.ServeUDP(ctx, aes67Conn); err != nil && !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "aes67 UDP service exited:", err)
			}
		}()
	}

	_, ledDisableMarkerErr := os.Stat("/system/chrome/rw/mcu_led_override_disabled")
	if ledDisableMarkerErr == nil {
		fmt.Fprintln(os.Stderr, "mcu led override disabled by local marker")
	} else if ledActuator := control.NewLEDActuator(backend); ledActuator != nil {
		ledCtrl := indicator.NewController(ledActuator, indicator.ObservedRGBMap())
		defer ledCtrl.Close()
		go func() {
			if err := ledCtrl.Start(ctx); err != nil || !ledCtrl.Supported() {
				return
			}
			fmt.Fprintln(os.Stderr, "mcu led override actuator active")
			if qt, ok := ledActuator.(interface{ EnableQuietTX(context.Context) bool }); ok {
				qt.EnableQuietTX(ctx)
			}
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			syncState := func() {
				st, quiet := currentIndicatorState(engine, policyPtr.Load(), &activeAnnouncementField)
				ledCtrl.SetState(st, quiet)
			}
			syncState()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					syncState()
				}
			}
		}()
	}

	if rxCounter, ok := backend.(interface{ TotalUARTRXBytes() int64 }); ok {
		go func() {
			// Preventive idle reboot safety net well below the ~5,330-byte 3.8.13-mrvl
			// ttyS0 RX lockup wall:
			// - Overnight quiet window (03:00-04:00 UTC): reboot cleanly once rx >= 2800
			//   (e.g. after ~60+ manual EQ changes).
			// - Emergency ceiling (any hour): reboot once rx >= 3800 while idle.
			const uartRXQuietThreshold int64 = 2800
			const uartRXHardThreshold int64 = 3800
			const uartRXIdleDuration = 2 * time.Minute
			ticker := time.NewTicker(60 * time.Second)
			defer ticker.Stop()
			var idleSince time.Time
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					rx := rxCounter.TotalUARTRXBytes()
					inQuietWindow := time.Now().UTC().Hour() == 3
					threshold := uartRXHardThreshold
					if inQuietWindow {
						threshold = uartRXQuietThreshold
					}
					if rx < threshold {
						idleSince = time.Time{}
						continue
					}
					st, _ := currentIndicatorState(engine, policyPtr.Load(), &activeAnnouncementField)
					_, otaErr := os.Stat("/system/chrome/rw/ota_pending")
					_, pttErr := os.Stat("/tmp/ptt_active")
					isIdle := st == indicator.StateIdle && !sshSessionActive() && otaErr != nil && pttErr != nil
					if !isIdle {
						idleSince = time.Time{}
						continue
					}
					if idleSince.IsZero() {
						idleSince = time.Now()
						fmt.Fprintf(os.Stderr, "%s uart rx=%d >= %d (quiet_window=%t); waiting for continuous idle before preventive reboot\n",
							time.Now().Format("2006/01/02 15:04:05"), rx, threshold, inQuietWindow)
						continue
					}
					if time.Since(idleSince) >= uartRXIdleDuration {
						fmt.Fprintf(os.Stderr, "%s uart rx budget reached (%d bytes, quiet_window=%t) while idle; performing preventive clean reboot\n",
							time.Now().Format("2006/01/02 15:04:05"), rx, inQuietWindow)
						_ = exec.Command("/bin/busybox", "sync").Run()
						if err := exec.Command("/system/bin/reboot").Run(); err != nil {
							_ = exec.Command("/bin/busybox", "reboot", "-f").Run()
						}
						return
					}
				}
			}
		}()
	}

	if *legacyListen != "" {
		legacySrv, err := legacyserver.NewServer(engine, *legacyListen)
		if err != nil {
			fmt.Fprintln(os.Stderr, "failed to start legacy server:", err)
			os.Exit(1)
		}
		defer legacySrv.Close()
		fmt.Printf("legacy compatibility server listening=%s\n", legacySrv.Addr())
	}

	if *pairingMode {
		if err := servePairing(ctx, engine, *listen, *discoverListen, *device, *storePath, *allowLAN, policyPtr.Load()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	token := os.Getenv("SPEAKER_DEV_TOKEN")
	handler, err := httpapi.Handler(engine, token)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	// Do not print the bearer token or arbitrary request headers.
	fmt.Printf("simulated backend; hardware_connected=false; listening=%s\n", listener.Addr())
	if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// servePairing runs the opt-in control-plane endpoint. The PIN comes from
// SPEAKER_PAIRING_PIN when explicitly set, or a local file next to the pairing
// store. Without a store a temporary PIN is printed for local display. The store must be an
// absolute path outside the repository and is written through on every token
// change, so a forced process death does not lose an issued token.
func servePairing(ctx context.Context, engine *control.Engine, listen, discoverListen, device, storePath string, allowLAN bool, policy *daemonPolicyAdapter) error {
	var store *pairing.Store
	if storePath != "" {
		if !filepath.IsAbs(storePath) {
			return errors.New("the pairing store path must be absolute")
		}
		var err error
		if store, err = pairing.NewStore(storePath); err != nil {
			return err
		}
		if err := store.Lock(); err != nil {
			return err
		}
		defer func() {
			_ = store.Unlock()
		}()
	}

	var (
		identity *pairing.Identity
		state    pairing.State
		loaded   bool
	)
	if store != nil {
		loadedIdentity, loadedState, err := store.Load(device)
		switch {
		case err == nil:
			identity, state, loaded = loadedIdentity, loadedState, true
		case errors.Is(err, os.ErrNotExist):
			// First start: generate and persist below.
		default:
			return err
		}
	}
	if identity == nil {
		var err error
		if identity, err = pairing.NewIdentity(device, nil); err != nil {
			return err
		}
	}
	manager, err := pairing.New(pairing.Config{
		DeviceID: device,
		TokenTTL: 10 * 365 * 24 * time.Hour,
	})
	if err != nil {
		return err
	}
	if loaded {
		if err := manager.Restore(state); err != nil {
			return err
		}
	}
	if store != nil {
		if _, statErr := os.Stat(storePath + ".pin"); statErr == nil {
			if err := manager.SetLocalPIN(storePath + ".pin"); err != nil {
				return fmt.Errorf("load room management PIN: %w", err)
			}
		} else if pin := os.Getenv("SPEAKER_PAIRING_PIN"); pin != "" {
			if err := manager.SetPIN(pin); err != nil {
				return fmt.Errorf("SPEAKER_PAIRING_PIN: %w", err)
			}
		} else if err := manager.SetLocalPIN(storePath + ".pin"); err != nil {
			return fmt.Errorf("initialize room management PIN: %w", err)
		}
	} else if pin := os.Getenv("SPEAKER_PAIRING_PIN"); pin != "" {
		if err := manager.SetPIN(pin); err != nil {
			return fmt.Errorf("SPEAKER_PAIRING_PIN: %w", err)
		}
	} else {
		generated, err := manager.RotatePIN()
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "pairing PIN for %s (display locally, not persisted): %s\n", device, generated)
	}

	var options []pairingapi.Option
	if store != nil {
		options = append(options, pairingapi.WithStore(store), pairingapi.WithPINPath(storePath+".pin"))
		if err := store.Save(identity, manager.Export()); err != nil {
			return err
		}
	}
	server, err := pairingapi.New(engine, identity, manager, options...)
	if err != nil {
		return err
	}
	var (
		listener net.Listener
		err2     error
	)
	if allowLAN {
		listener, err2 = server.ListenLAN(listen)
	} else {
		listener, err2 = server.Listen(listen)
	}
	if err2 != nil {
		return err2
	}
	var discoverSuffix string
	if discoverListen != "" {
		host, portStr, err := net.SplitHostPort(listener.Addr().String())
		if err != nil {
			_ = listener.Close()
			return err
		}
		portNum, err := strconv.Atoi(portStr)
		if err != nil {
			_ = listener.Close()
			return err
		}
		rec, err := discovery.FromIdentity(identity)
		if err != nil {
			_ = listener.Close()
			return err
		}
		responder, err := discovery.NewResponder(discovery.Advertisement{
			Record: rec,
			Host:   host,
			Port:   uint16(portNum),
		})
		if err != nil {
			_ = listener.Close()
			return err
		}
		udpSrv, err := responder.ListenLoopback(discoverListen)
		if err != nil {
			_ = listener.Close()
			return err
		}
		defer func() {
			_ = udpSrv.Close()
		}()
		go func() {
			_ = udpSrv.Serve(ctx)
		}()
		discoverSuffix = fmt.Sprintf("; discover=%s", udpSrv.Addr())
	}
	if allowLAN {
		_, portStr, err := net.SplitHostPort(listener.Addr().String())
		if err == nil {
			if portNum, err := strconv.Atoi(portStr); err == nil {
				if rec, err := discovery.FromIdentity(identity); err == nil {
					if lanMDNS, err := discovery.ListenLANMulticast(rec, "wlan0", uint16(portNum)); err == nil {
						defer func() { _ = lanMDNS.Close() }()
						go func() { _ = lanMDNS.Serve(ctx) }()
						if policy != nil {
							policy.lanMDNS.Store(lanMDNS)
							go func() {
								for i := 0; i < 6 && ctx.Err() == nil; i++ {
									if policy.refreshAirPlayMDNS() {
										break
									}
									time.Sleep(500 * time.Millisecond)
								}
								ticker := time.NewTicker(15 * time.Second)
								defer ticker.Stop()
								for {
									select {
									case <-ctx.Done():
										return
									case <-ticker.C:
										policy.refreshAirPlayMDNS()
									}
								}
							}()
						}
					}
				}
			}
		}
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	snap := engine.Snapshot()
	fmt.Printf("pairing endpoint; backend %s; hardware_connected=%t; device=%s; url=https://%s; fingerprint=%s%s\n", snap.Backend, snap.HardwareConnected, device, listener.Addr(), server.Fingerprint(), discoverSuffix)
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func currentIndicatorState(engine *control.Engine, pa *daemonPolicyAdapter, annField *atomic.Value) (indicator.State, bool) {
	if engine == nil {
		return indicator.StateIdle, false
	}
	snap := engine.Snapshot()
	quiet := false
	if s, ok := snap.Settings["night_mode"]; ok {
		switch nm := s.Reported.(type) {
		case bool:
			quiet = nm
		case int:
			quiet = nm != 0
		case float64:
			quiet = nm != 0
		}
	}
	if _, err := os.Stat("/system/chrome/rw/ota_pending"); err == nil {
		return indicator.StateUpdating, quiet
	}
	if _, err := os.Stat("/tmp/admin_led_active"); err == nil || sshSessionActive() {
		return indicator.StateAdmin, quiet
	}
	if _, err := os.Stat("/tmp/ptt_active"); err == nil {
		return indicator.StateAnnouncement, quiet
	}
	if annField != nil {
		if field, _ := annField.Load().(string); field != "" {
			return indicator.StateAnnouncement, quiet
		}
	}
	if pa != nil {
		if pa.airplayActive.Load() {
			return indicator.StateAirPlay, quiet
		}
		pa.playbackMu.RLock()
		apMetaActive := pa.airplayMeta.Active
		pa.playbackMu.RUnlock()
		if apMetaActive {
			return indicator.StateAirPlay, quiet
		}
		if sink := pa.btSink.Load(); sink != nil && sink.IsStreaming() {
			return indicator.StateBluetooth, quiet
		}
		if pa.btGuestPairing.Load() {
			return indicator.StatePairing, quiet
		}
	}
	if snap.Source.Policy != nil && snap.Source.Policy.Active != nil {
		if st, ok := indicator.StateForSource(string(snap.Source.Policy.Active.Session.Source)); ok {
			return st, quiet
		}
	}
	hw := engine.HardwareAudioStatus()
	switch hw.Source {
	case "aux":
		return indicator.StateAux, quiet
	case "bluetooth":
		return indicator.StateBluetooth, quiet
	case "cast":
		if castShellRunning() && !castShellBlocked() {
			return indicator.StateCast, quiet
		}
	}
	return indicator.StateIdle, quiet
}

func sshSessionActive() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	matches, err := filepath.Glob("/proc/[0-9]*/comm")
	if err != nil {
		return false
	}
	count := 0
	for _, p := range matches {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(b)) == "dropbear" {
			count++
			if count > 1 {
				return true
			}
		}
	}
	return false
}

func selectBackend(mode, uartDevice string) (control.Backend, error) {
	switch mode {
	case "none", "":
		return &control.Simulated{Delay: 20 * time.Millisecond}, nil
	case "inner":
		return &control.SimulatedBridge{Outer: false, Delay: 20 * time.Millisecond}, nil
	case "outer":
		return &control.SimulatedBridge{Outer: true, Delay: 20 * time.Millisecond}, nil
	case "stock-mcu":
		return &control.SimulatedBridge{StockMCU: true, Delay: 20 * time.Millisecond}, nil
	case "uart":
		return control.OpenUARTBridge(uartDevice)
	default:
		return nil, fmt.Errorf("unsupported -bridge-mode %q (want none, inner, outer, stock-mcu, or uart)", mode)
	}
}

type daemonPolicyAdapter struct {
	ctx              context.Context
	engine           *control.Engine
	announce         *announcement.Producer
	aes67            *aes67.Producer
	airplay          *airplay.Service
	a2dp             *bluetooth.A2DPProducer
	lanMDNS          atomic.Pointer[discovery.LANMulticastServer]
	airplayActive    atomic.Bool
	btMu             sync.Mutex
	btSink           atomic.Pointer[bluetooth.UserChannelSink]
	btEnabled        atomic.Bool
	btDone           <-chan struct{}
	btState          atomic.Value // Bluetooth service lifecycle, independent of MCU field readback.
	btGuestPairing   atomic.Bool
	btPinMu          sync.Mutex
	btPinEnabled     bool
	btPin            string
	btVolOnce        sync.Once
	btVolCh          chan int
	btPeerMu         sync.RWMutex
	btPeerConnected  bool
	btPeerName       string
	btPeerAddr       string
	btLocalAddr      string
	systemActionBusy atomic.Bool
	playbackMu        sync.RWMutex
	airplayMeta       airplay.Metadata
	airplayVolOnce    sync.Once
	airplayVolCh      chan airplayVolumeRequest
	airplayVolApplied bool
	lastAirPlayVolPct int
	lastAirPlayMuted  bool
	priorityLevel     string
	priorityOwner    string
	priorityLabel    string
	priorityExpires  time.Time
	prioritySetAt    time.Time
	priorityGen      uint64
	priorityTimer    *time.Timer
}

func (a *daemonPolicyAdapter) OnSoftwareReset() error {
	if !a.systemActionBusy.CompareAndSwap(false, true) {
		return control.ErrSystemActionInProgress
	}
	go func() {
		time.Sleep(350 * time.Millisecond)
		if sink := a.btSink.Load(); sink != nil {
			sink.SuspendActiveStream()
		}
		if a.a2dp != nil {
			a.a2dp.ForceStop()
		}
		_ = os.Remove("/tmp/ptt_active")
		_ = os.Remove("/system/chrome/rw/airplay_disabled")
		_ = os.Remove("/system/chrome/rw/cast_enabled")
		stopCastShell()
		if a.engine != nil {
			resetFields := []struct {
				name  string
				value int
			}{
				{"aux_available", 0},
				{"output", 1},
				{"loudness", 0},
				{"night_mode", 0},
				{"preset_index", 0},
				{"bass", 0},
				{"mid", 0},
				{"treble", 0},
				{"balance", 0},
				{"bluetooth_pairable", 0},
				{"cast_available", 0},
			}
			for _, f := range resetFields {
				cmdID := fmt.Sprintf("swreset-%d-%s", time.Now().UnixNano(), f.name)
				if _, _, err := a.engine.Submit(cmdID, f.name, f.value, 600*time.Millisecond); err == nil {
					deadline := time.Now().Add(700 * time.Millisecond)
					for time.Now().Before(deadline) {
						c, ok := a.engine.Command(cmdID)
						if ok && c.Status != "accepted" && c.Status != "running" {
							break
						}
						time.Sleep(25 * time.Millisecond)
					}
				}
			}
			vol := 55
			linked := true
			muted := false
			src := "wifi"
			if _, err := a.engine.UpdateHardwareAudio(control.HardwareAudioUpdate{
				Volume:         &vol,
				ChannelsLinked: &linked,
				Muted:          &muted,
				Source:         &src,
			}); err != nil {
				fmt.Fprintf(os.Stderr, "software reset hw-audio warning: %v\n", err)
			}
		}
		_ = exec.Command("/bin/busybox", "sync").Run()
		_ = exec.Command("/bin/busybox", "killall", "shairport-sync", "nqptp").Run()
		os.Exit(0)
	}()
	return nil
}

func (a *daemonPolicyAdapter) OnReboot() error {
	if !a.systemActionBusy.CompareAndSwap(false, true) {
		return control.ErrSystemActionInProgress
	}
	go func() {
		time.Sleep(350 * time.Millisecond)
		_ = exec.Command("/bin/busybox", "sync").Run()
		if err := exec.Command("/system/bin/reboot").Run(); err != nil {
			_ = exec.Command("/bin/busybox", "reboot", "-f").Run()
		}
	}()
	return nil
}

func (a *daemonPolicyAdapter) OnFactoryReset() error {
	if !a.systemActionBusy.CompareAndSwap(false, true) {
		return control.ErrSystemActionInProgress
	}
	go func() {
		time.Sleep(350 * time.Millisecond)
		if sink := a.btSink.Load(); sink != nil {
			sink.SuspendActiveStream()
		}
		if a.a2dp != nil {
			a.a2dp.ForceStop()
		}
		stopCastShell()
		_ = os.Remove("/tmp/aux_active")
		_ = os.Remove("/tmp/ptt_active")
		script := "/system/chrome/rw/golden/restore-golden.sh"
		if _, err := os.Stat(script); err != nil {
			script = "/system/chrome/rw/runtime/restore-golden.sh"
		}
		if _, err := os.Stat(script); err == nil {
			if out, err := exec.Command("/bin/busybox", "sh", script, "factory").CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "factory reset script failed: %v (%s)\n", err, out)
			}
			_ = exec.Command("/bin/busybox", "killall", "nqptp", "cast_shell", "shairport-sync").Run()
			os.Exit(0)
			return
		}
		for _, path := range []string{
			"/system/chrome/rw/wpa.conf",
			"/data/wifi/wpa.conf",
			"/data/wifi/wpa_supplicant.conf",
			"/system/chrome/rw/setup-failure",
			"/system/chrome/rw/ota_pending",
			"/system/chrome/rw/airplay_disabled",
			"/system/chrome/rw/cast_enabled",
			"/system/chrome/rw/loudness-eq.json",
			"/system/chrome/rw/hw-audio.json",
			"/system/chrome/rw/bt-keys.json",
			"/system/chrome/rw/bt-keys.json.meta",
			"/system/chrome/rw/bt-pin.json",
			"/system/chrome/rw/device_name",
			"/system/chrome/rw/ssh_disabled",
			"/system/chrome/rw/admin-auth.json",
			"/system/chrome/rw/speakerd-pairing.json",
			"/system/chrome/rw/speakerd-pairing.json.lock",
			"/system/chrome/rw/speakerd-pairing.json.pin",
			"/system/chrome/rw/runtime/network-queue/pending",
			"/dev/lithe-network/setup-requested",
			"/dev/lithe-network/ap-ticks",
		} {
			_ = os.Remove(path)
		}
		_ = exec.Command("/bin/busybox", "sync").Run()
		_ = exec.Command("/bin/busybox", "sh", "/system/chrome/rw/runtime/network-manager.sh", "boot").Run()
		_ = exec.Command("/bin/busybox", "killall", "nqptp", "cast_shell", "shairport-sync").Run()
		os.Exit(0)
	}()
	return nil
}

func (a *daemonPolicyAdapter) IsSSHRunning() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	return exec.Command("/bin/busybox", "pidof", "dropbear").Run() == nil
}

func (a *daemonPolicyAdapter) SetSSHEnabled(enabled bool) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	const disabledFlag = "/system/chrome/rw/ssh_disabled"
	if !enabled {
		if err := os.WriteFile(disabledFlag+".tmp", []byte("1\n"), 0600); err != nil {
			return err
		}
		if err := os.Rename(disabledFlag+".tmp", disabledFlag); err != nil {
			_ = os.Remove(disabledFlag + ".tmp")
			return err
		}
		_ = exec.Command("/bin/busybox", "sync").Run()
		_ = exec.Command("/bin/busybox", "killall", "dropbear").Run()
		return nil
	}
	if err := os.Remove(disabledFlag); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = exec.Command("/bin/busybox", "sync").Run()
	if !a.IsSSHRunning() {
		cmd := `R=/system/chrome/rw/runtime; if [ -x "$R/bin/dropbear" ] && [ -f /system/chrome/rw/ssh/dropbear_ed25519_host_key ]; then "$R/bin/dropbear" -s -g -p 22 -r /system/chrome/rw/ssh/dropbear_ed25519_host_key -P /tmp/dropbear.pid >/dev/null 2>&1 || true; fi`
		return exec.Command("/bin/busybox", "sh", "-c", cmd).Run()
	}
	return nil
}

func (a *daemonPolicyAdapter) OnSoftwareVolume(field string, pct int) {
	// Hardware sessions set their independent gain at start.
	if a.engine != nil && a.engine.Snapshot().Backend == "uart" {
		return
	}
	switch field {
	case "volume_automation":
		if a.announce != nil {
			a.announce.SetVolumePercent(pct)
		}
	case "volume_aes67_mic":
		if a.aes67 != nil {
			a.aes67.SetMicVolumePercent(pct)
		}
	case "volume_phone_ptt":
		if a.aes67 != nil {
			a.aes67.SetPhonePTTVolumePercent(pct)
		}
	}
}

func (a *daemonPolicyAdapter) OnAirPlayAuth(enabled bool, configSnippet string) {
	if a.airplay != nil {
		a.airplay.ApplyAuthPolicy(enabled, configSnippet)
		return
	}
	if runtime.GOOS != "linux" {
		return
	}
	const confPath = "/system/chrome/rw/runtime/shairport-sync.conf"
	raw, err := os.ReadFile(confPath)
	if err != nil {
		return
	}
	var out []string
	inGeneral := false
	inserted := false
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "general") && strings.Contains(trimmed, "{") {
			inGeneral = true
			out = append(out, line)
			continue
		}
		if inGeneral && strings.HasPrefix(trimmed, "password") {
			continue
		}
		if inGeneral && strings.HasPrefix(trimmed, "};") {
			if enabled && configSnippet != "" {
				out = append(out, "  "+configSnippet)
				inserted = true
			}
			inGeneral = false
		}
		out = append(out, line)
	}
	if enabled && !inserted && configSnippet != "" {
		out = append(out, configSnippet)
	}
	_ = os.WriteFile(confPath, []byte(strings.Join(out, "\n")), 0600)
	_ = exec.Command("/bin/busybox", "killall", "shairport-sync").Run()
	go func() {
		time.Sleep(600 * time.Millisecond)
		a.refreshAirPlayMDNS()
	}()
}

func (a *daemonPolicyAdapter) OnAuxAvailable(enabled bool) {
	if runtime.GOOS != "linux" || a.engine == nil {
		return
	}
	// AUX is a temporary receiver suspension, not a change to the user's
	// persistent AirPlay preference. The launcher also honors this runtime gate.
	if enabled {
		if err := os.WriteFile("/tmp/aux_active", []byte("1\n"), 0600); err != nil {
			fmt.Fprintf(os.Stderr, "exclusive AUX gate failed: %v\n", err)
			return
		}
	} else {
		_ = os.Remove("/tmp/aux_active")
	}
	target := ""
	if enabled {
		target = "aux"
	} else if current := a.engine.HardwareAudioStatus().Source; current == "aux" {
		target = "wifi"
	}
	if target != "" {
		if _, err := a.engine.UpdateHardwareAudio(control.HardwareAudioUpdate{Source: &target}); err != nil {
			fmt.Fprintf(os.Stderr, "AUX input handoff failed: %v\n", err)
		}
	}
	snapshot := a.engine.Snapshot()
	a.applyAirPlayReceiver(!enabled && snapshot.Settings["airplay_available"].Reported == true)
	if !enabled && snapshot.Settings["cast_available"].Reported == true {
		_ = os.Remove("/tmp/cast_disabled")
		go startCastShell()
	} else {
		stopCastShell()
	}
	a.OnBluetoothAvailable(!enabled && snapshot.Settings["bluetooth_available"].Reported == true)
	a.OnBluetoothGuestPairing(!enabled && snapshot.Settings["bluetooth_pairable"].Reported == true)
}

func (a *daemonPolicyAdapter) OnAirPlayAvailable(enabled bool) {
	if runtime.GOOS != "linux" {
		return
	}
	const disabledFlag = "/system/chrome/rw/airplay_disabled"
	if enabled {
		_ = os.Remove(disabledFlag)
	} else {
		_ = os.WriteFile(disabledFlag, []byte("1\n"), 0600)
	}
	a.applyAirPlayReceiver(enabled)
}

func (a *daemonPolicyAdapter) OnCastAvailable(enabled bool) {
	if runtime.GOOS != "linux" {
		return
	}
	const enabledFlag = "/system/chrome/rw/cast_enabled"
	const runtimeDisabledFlag = "/tmp/cast_disabled"
	if enabled {
		_ = os.WriteFile(enabledFlag, []byte("1\n"), 0600)
		_ = os.Remove(runtimeDisabledFlag)
		go startCastShell()
		return
	}
	_ = os.Remove(enabledFlag)
	_ = os.WriteFile(runtimeDisabledFlag, []byte("1\n"), 0600)
	stopCastShell()
}

func writeFileAtomicMode(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (a *daemonPolicyAdapter) OnDeviceName(name string) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	const deviceNameFile = "/system/chrome/rw/device_name"
	if err := writeFileAtomicMode(deviceNameFile, []byte(name+"\n"), 0644); err != nil {
		return fmt.Errorf("persist device_name: %w", err)
	}
	_ = exec.Command("/bin/busybox", "sync").Run()

	// Update shairport-sync.conf general.name atomically.
	if raw, err := os.ReadFile(shairportConfPath); err == nil {
		normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
		lines := strings.Split(normalized, "\n")
		inGeneral := false
		replaced := false
		for i, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "general") && strings.Contains(trimmed, "{") {
				inGeneral = true
				continue
			}
			if inGeneral && strings.HasPrefix(trimmed, "name =") {
				lines[i] = fmt.Sprintf(`  name = "%s";`, name)
				replaced = true
				break
			}
			if inGeneral && strings.HasPrefix(trimmed, "};") {
				lines[i] = fmt.Sprintf("  name = \"%s\";\n%s", name, line)
				replaced = true
				break
			}
		}
		if replaced {
			_ = writeFileAtomicMode(shairportConfPath, []byte(strings.Join(lines, "\n")), 0600)
		}
	}

	// Update live Bluetooth Classic friendly name + EIR immediately.
	if sink := a.btSink.Load(); sink != nil {
		_ = sink.SetLocalName(name)
	}

	// Set OS hostname immediately so Wi-Fi/local network identity matches.
	slug := httpapi.DeviceHostnameSlug(name)
	_ = exec.Command("/bin/busybox", "hostname", slug).Run()

	// Restart AirPlay and Google Cast asynchronously so the HTTP response returns promptly.
	go func() {
		if shairportSyncRunning() && !airPlayReceiverBlocked() {
			stopShairportSyncAndWait(500 * time.Millisecond)
			startShairportSync()
			time.Sleep(600 * time.Millisecond)
			a.refreshAirPlayMDNS()
		} else {
			a.refreshAirPlayMDNS()
		}
		if castShellRunning() && !castShellBlocked() {
			stopCastShell()
			startCastShell()
		}
	}()
	return nil
}

var (
	castLifecycleMu     sync.Mutex
	activePolicyAdapter atomic.Pointer[daemonPolicyAdapter]
)

func castShellRunning() bool {
	return exec.Command("/bin/busybox", "pidof", "cast_shell").Run() == nil
}

func castShellBlocked() bool {
	if _, err := os.Stat("/system/chrome/rw/cast_enabled"); err != nil {
		return true
	}
	for _, path := range []string{"/tmp/cast_disabled", "/tmp/aux_active", "/tmp/ptt_active"} {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	if pa := activePolicyAdapter.Load(); pa != nil {
		if pa.airplayActive.Load() {
			return true
		}
		if sink := pa.btSink.Load(); sink != nil && sink.IsStreaming() {
			return true
		}
	}
	return false
}

func stopCastShell() {
	if runtime.GOOS != "linux" {
		return
	}
	castLifecycleMu.Lock()
	defer castLifecycleMu.Unlock()
	if !castShellRunning() {
		return
	}
	_ = exec.Command("/bin/busybox", "killall", "cast_shell", "cast_cli").Run()
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if !castShellRunning() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = exec.Command("/bin/busybox", "killall", "-9", "cast_shell", "cast_cli").Run()
	time.Sleep(50 * time.Millisecond)
}

func startCastShell() {
	if runtime.GOOS != "linux" {
		return
	}
	castLifecycleMu.Lock()
	defer castLifecycleMu.Unlock()
	const binPath = "/system/chrome/cast_shell"
	info, err := os.Stat(binPath)
	if err != nil || info.IsDir() {
		return
	}
	if castShellBlocked() || castShellRunning() {
		return
	}
	roomName := ""
	if raw, err := os.ReadFile("/system/chrome/rw/device_name"); err == nil {
		roomName = strings.TrimSpace(strings.SplitN(string(raw), "\n", 2)[0])
	}
	if roomName == "" {
		roomName = readSpeakerDisplayName()
	}
	_ = os.MkdirAll("/system/chrome/app_rwdata", 0700)
	logFile, err := os.OpenFile("/tmp/cast-shell.log", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cast_shell log open failed: %v\n", err)
		return
	}
	cmd := exec.Command(binPath,
		"--accept-resource-provider=false",
		"--alsa-check-close-timeout=500",
		"--alsa-output-device=hw:0,0",
		"--alsa-enable-upsampling=true",
		"--alsa-output-buffer-size=12288",
		"--alsa-output-period-size=1024",
		"--alsa-output-avail-min=512",
		"--alsa-output-start-threshold=4096",
		"--app-config-path=/fakeapp.conf",
		"--blink-platform-log-channels=Media",
		"--netif-for-unique-ids=wlan0",
		"--wpa-supplicant-unix-socket-path=/tmp/cast-wpa-noop",
		"--update-engine-unix-socket-path=/tmp/cast-updater-noop",
		"--no-daily-reboot=true",
		"--disable-dial=true",
		"--disable-images-for-app-id=*|1B11061A",
		"--enable-background-apps=true",
		"--enable-multizone=true",
		"--enable-hi-res-audio-support=true",
		"--enable-multichannel=true",
		"--setup-support-guest-mode=0",
		"--default-eureka-name-prefix="+roomName,
		"--idle-screen=false",
		"--skip-gpu-data-loading",
	)
	cmd.Dir = "/system/chrome"
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(os.Environ(),
		"LD_LIBRARY_PATH=/system/chrome/lib:/lib:/system/lib",
		"HOME=/system/chrome/app_rwdata",
		"XDG_CONFIG_HOME=/system/chrome/app_rwdata",
	)
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		fmt.Fprintf(os.Stderr, "cast_shell launch failed: %v\n", err)
		return
	}
	fmt.Fprintf(os.Stderr, "cast_shell started pid=%d room=%q (isolated wpa/updater)\n", cmd.Process.Pid, roomName)
	go func() {
		_ = cmd.Wait()
		_ = logFile.Close()
	}()
}

func (a *daemonPolicyAdapter) applyAirPlayReceiver(enabled bool) {
	if enabled {
		startShairportSync()
		go func() {
			time.Sleep(600 * time.Millisecond)
			a.refreshAirPlayMDNS()
		}()
		return
	}
	stopShairportSync()
	if srv := a.lanMDNS.Load(); srv != nil {
		_ = srv.SetAirPlayInfo(nil)
	}
}

func (a *daemonPolicyAdapter) refreshAirPlayMDNS() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	srv := a.lanMDNS.Load()
	if srv == nil {
		return false
	}
	if airPlayReceiverBlocked() {
		_ = srv.SetAirPlayInfo(nil)
		return true
	}
	info, err := discovery.FetchLocalAirPlayInfo("127.0.0.1:7000", 7000)
	if err != nil {
		return false
	}
	_ = srv.SetAirPlayInfo(&info)
	return true
}

const (
	shairportConfPath = "/system/chrome/rw/runtime/shairport-sync.conf"
	preemptSocketPath = "/tmp/speakerd-preempt.sock"
)

func shairportSyncRunning() bool {
	return exec.Command("/bin/busybox", "pidof", "shairport-sync").Run() == nil
}

func startShairportSync() {
	if airPlayReceiverBlocked() || shairportSyncRunning() {
		return
	}
	_ = exec.Command("/bin/busybox", "sh", "-c", "R=/system/chrome/rw/runtime; if [ -x \"$R/receivers/current/shairport-sync\" ]; then LD_LIBRARY_PATH=\"$R/receivers/current/lib:$R/lib:/lib:/system/lib\" /bin/busybox setsid \"$R/receivers/current/shairport-sync\" -c \"$R/shairport-sync.conf\" >/tmp/shairport.log 2>&1 </dev/null & fi").Run()
}

func airPlayReceiverBlocked() bool {
	for _, path := range []string{"/system/chrome/rw/airplay_disabled", "/tmp/aux_active", "/tmp/ptt_active"} {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	return false
}

func stopShairportSync() {
	_ = exec.Command("/bin/busybox", "killall", "shairport-sync").Run()
}

func stopShairportSyncAndWait(timeout time.Duration) {
	if !shairportSyncRunning() {
		return
	}
	stopShairportSync()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !shairportSyncRunning() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = exec.Command("/bin/busybox", "killall", "-9", "shairport-sync").Run()
	time.Sleep(40 * time.Millisecond)
}

func ensureShairportSessionControl() {
	raw, err := os.ReadFile(shairportConfPath)
	if err != nil {
		return
	}
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	hasPreempt := strings.Contains(normalized, "-preempt-airplay")
	hasTimeout := strings.Contains(normalized, "active_state_timeout")
	hasRegtype := strings.Contains(normalized, `regtype = "_sps-internal._tcp"`)
	if hasPreempt && hasTimeout && hasRegtype {
		return
	}
	lines := strings.Split(normalized, "\n")
	var out []string
	inGeneral := false
	inSessionControl := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "sessioncontrol") && strings.Contains(trimmed, "{") {
			inSessionControl = true
			continue
		}
		if inSessionControl {
			if strings.HasPrefix(trimmed, "};") {
				inSessionControl = false
			}
			continue
		}
		if strings.HasPrefix(trimmed, "general") && strings.Contains(trimmed, "{") {
			inGeneral = true
			out = append(out, line)
			continue
		}
		if inGeneral && strings.HasPrefix(trimmed, "regtype") {
			continue
		}
		if inGeneral && strings.HasPrefix(trimmed, "};") {
			out = append(out, `  regtype = "_sps-internal._tcp";`)
			inGeneral = false
		}
		out = append(out, line)
	}
	snippet := "\nsessioncontrol = {\n" +
		"  run_this_before_entering_active_state = \"/system/chrome/rw/runtime/bin/speakerd -preempt-airplay=start\";\n" +
		"  run_this_before_play_begins = \"/system/chrome/rw/runtime/bin/speakerd -preempt-airplay=start\";\n" +
		"  run_this_after_exiting_active_state = \"/system/chrome/rw/runtime/bin/speakerd -preempt-airplay=stop\";\n" +
		"  active_state_timeout = 2.0;\n" +
		"  wait_for_completion = \"yes\";\n" +
		"  allow_session_interruption = \"yes\";\n" +
		"};\n"
	updated := strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n" + snippet
	if err := os.WriteFile(shairportConfPath, []byte(updated), 0600); err != nil {
		fmt.Fprintf(os.Stderr, "shairport sessioncontrol update failed: %v\n", err)
		return
	}
	fmt.Println("shairport-sync: updated AirPlay 2 regtype and sessioncontrol hooks")
	if shairportSyncRunning() {
		if _, err := os.Stat("/system/chrome/rw/airplay_disabled"); os.IsNotExist(err) {
			stopShairportSyncAndWait(400 * time.Millisecond)
			startShairportSync()
		}
	}
}

func runPreemptAirPlayClient(action string) int {
	act := strings.TrimSpace(action)
	if act != "start" && act != "stop" {
		fmt.Fprintf(os.Stderr, "-preempt-airplay expects start or stop (got %q)\n", action)
		return 2
	}
	conn, err := net.DialTimeout("unix", preemptSocketPath, 1500*time.Millisecond)
	if err != nil {
		// Never fail shairport-sync startup if speakerd socket isn't ready yet.
		return 0
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2500 * time.Millisecond))
	if _, err := conn.Write([]byte(act + "\n")); err != nil {
		return 0
	}
	var ack [32]byte
	_, _ = conn.Read(ack[:])
	return 0
}

func servePreemptSocket(ctx context.Context, a *daemonPolicyAdapter, btRespawnGen *atomic.Uint64) {
	_ = os.Remove(preemptSocketPath)
	ln, err := net.Listen("unix", preemptSocketPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to listen on preempt socket %s: %v\n", preemptSocketPath, err)
		return
	}
	_ = os.Chmod(preemptSocketPath, 0600)
	go func() {
		<-ctx.Done()
		_ = ln.Close()
		_ = os.Remove(preemptSocketPath)
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2500 * time.Millisecond))
				var buf [64]byte
				n, err := conn.Read(buf[:])
				if err != nil || n == 0 {
					return
				}
				switch strings.TrimSpace(string(buf[:n])) {
				case "start":
					wasActive := a.airplayActive.Swap(true)
					needPreempt := !wasActive || (a.engine != nil && a.engine.HardwareAudioStatus().Source == "bluetooth")
					if needPreempt {
						fmt.Printf("%s airplay sessioncontrol: preempt start -> suspending active bluetooth/cast\n", time.Now().Format("2006/01/02 15:04:05"))
					}
					stopCastShell()
					if btRespawnGen != nil {
						btRespawnGen.Add(1)
					}
					if sink := a.btSink.Load(); sink != nil {
						sink.SuspendActiveStream()
					}
					if a.a2dp != nil {
						a.a2dp.ForceStop()
					}
					if a.engine != nil {
						go func() {
							if a.engine.HardwareAudioStatus().Source != "wifi" {
								src := "wifi"
								if _, err := a.engine.SetHardwareAudio(nil, nil, &src); err != nil {
									fmt.Fprintf(os.Stderr, "%s airplay takeover hardware source switch warning: %v\n", time.Now().Format("2006/01/02 15:04:05"), err)
								}
							}
							if err := a.engine.WakeHardwareAudio(); err != nil {
								fmt.Fprintf(os.Stderr, "%s airplay hardware wake warning: %v\n", time.Now().Format("2006/01/02 15:04:05"), err)
							}
						}()
					}
					a.notifyHardwareAudioChanged()
				case "stop":
					fmt.Printf("%s airplay sessioncontrol: preempt stop\n", time.Now().Format("2006/01/02 15:04:05"))
					wasActive := a.airplayActive.Swap(false)
					a.onAirPlaySessionStop(wasActive)
					startCastShell()
				}
				_, _ = conn.Write([]byte("ok\n"))
			}(c)
		}
	}()
}

const (
	btDriverModulePath = "/lib/modules/3.8.13-mrvl/kernel/arch/arm/mach-berlin/modules/bt_sd8887/bt8xxx.ko"
	btProxyBinPath     = "/system/chrome/rw/runtime/bin/bt-hci-proxy"
	btProxySocketPath  = "/tmp/bt-hci-proxy.sock"
)

func bluetoothDriverPresent() bool {
	if _, err := os.Stat("/sys/class/bluetooth/hci0"); err == nil {
		return true
	}
	_, err := os.Stat(btDriverModulePath)
	return err == nil
}

func (a *daemonPolicyAdapter) notifyHardwareAudioChanged() {
	if a.engine != nil {
		a.engine.NotifyHardwareAudioChanged()
	}
}

func (a *daemonPolicyAdapter) OnBluetoothGuestPairing(allowed bool) {
	a.btGuestPairing.Store(allowed)
	if sink := a.btSink.Load(); sink != nil {
		_ = sink.SetDiscoverable(allowed)
	}
}

func (a *daemonPolicyAdapter) OnBluetoothPin(enabled bool, pin string) {
	a.btPinMu.Lock()
	a.btPinEnabled = enabled
	a.btPin = pin
	a.btPinMu.Unlock()
	if sink := a.btSink.Load(); sink != nil {
		_ = sink.SetPinPolicy(enabled, pin)
	}
}

func (a *daemonPolicyAdapter) OnHardwareVolume(pct int) {
	if sink := a.btSink.Load(); sink != nil {
		_ = sink.SetVolume(pct)
	}
}

func (a *daemonPolicyAdapter) enqueueBluetoothVolume(pct int) {
	a.btVolOnce.Do(func() {
		a.btVolCh = make(chan int, 1)
		go func() {
			for v := range a.btVolCh {
				if a.engine == nil {
					continue
				}
				hw := a.engine.HardwareAudioStatus()
				var link *bool
				if hw.OutputMode == 1 && !hw.ChannelsLinked {
					linked := true
					link = &linked
				}
				vol := v
				var mutedPtr *bool
				if vol > 0 && hw.Muted {
					unmute := false
					mutedPtr = &unmute
				}
				if _, err := a.engine.UpdateHardwareAudio(control.HardwareAudioUpdate{
					Volume:         &vol,
					Muted:          mutedPtr,
					ChannelsLinked: link,
				}); err != nil {
					fmt.Fprintf(os.Stderr, "bluetooth avrcp volume update failed: %v\n", err)
				}
			}
		}()
	})
	for attempts := 0; attempts < 3; attempts++ {
		select {
		case a.btVolCh <- pct:
			return
		default:
			select {
			case <-a.btVolCh:
			default:
			}
		}
	}
}

func (a *daemonPolicyAdapter) BluetoothServiceState() string {
	if a.a2dp == nil || !bluetoothDriverPresent() {
		return "unavailable"
	}
	if state, ok := a.btState.Load().(string); ok {
		return state
	}
	return "disabled"
}

func (a *daemonPolicyAdapter) BluetoothPeerState() (connected bool, peerName, peerAddr, localAddr string) {
	a.btPeerMu.RLock()
	defer a.btPeerMu.RUnlock()
	return a.btPeerConnected, a.btPeerName, a.btPeerAddr, a.btLocalAddr
}

func (a *daemonPolicyAdapter) PlaybackState() control.PlaybackMetadata {
	a.playbackMu.RLock()
	defer a.playbackMu.RUnlock()
	now := time.Now()
	pLevel := a.priorityLevel
	pOwner := a.priorityOwner
	pLabel := a.priorityLabel
	var pExp int64
	if pLevel == "high" {
		if !a.priorityExpires.IsZero() && now.After(a.priorityExpires) {
			pLevel, pOwner, pLabel = "", "", ""
		} else if !a.priorityExpires.IsZero() {
			pExp = a.priorityExpires.Unix()
		}
	}
	return control.PlaybackMetadata{
		AirPlayActive:     a.airplayActive.Load() || a.airplayMeta.Active,
		AirPlayClientName: a.airplayMeta.ClientName,
		AirPlayTitle:      a.airplayMeta.Title,
		AirPlayArtist:     a.airplayMeta.Artist,
		PriorityLevel:     pLevel,
		PriorityOwner:     pOwner,
		PriorityLabel:     pLabel,
		PriorityExpiresAt: pExp,
	}
}

func (a *daemonPolicyAdapter) IsHighPriorityActive() bool {
	a.playbackMu.RLock()
	defer a.playbackMu.RUnlock()
	return a.priorityLevel == "high" && (a.priorityExpires.IsZero() || time.Now().Before(a.priorityExpires))
}

type airplayVolumeRequest struct {
	pct    int
	muted  bool
	db     float64
	client string
}

func (a *daemonPolicyAdapter) enqueueAirPlayVolume(req airplayVolumeRequest) {
	a.airplayVolOnce.Do(func() {
		a.airplayVolCh = make(chan airplayVolumeRequest, 1)
		go func() {
			for r := range a.airplayVolCh {
				a.applyAirPlayVolume(r)
			}
		}()
	})
	for attempts := 0; attempts < 3; attempts++ {
		select {
		case a.airplayVolCh <- req:
			return
		default:
			select {
			case <-a.airplayVolCh:
			default:
			}
		}
	}
}

func (a *daemonPolicyAdapter) applyAirPlayVolume(req airplayVolumeRequest) {
	if a.engine == nil {
		return
	}
	hw := a.engine.HardwareAudioStatus()
	if hw.Muted == req.muted && (req.muted || hw.Volume == req.pct) {
		return
	}
	if req.muted {
		muted := true
		_, _ = a.engine.UpdateHardwareAudio(control.HardwareAudioUpdate{Muted: &muted})
	} else {
		vol := req.pct
		muted := false
		_, _ = a.engine.UpdateHardwareAudio(control.HardwareAudioUpdate{Volume: &vol, Muted: &muted})
	}
	fmt.Printf("airplay pvol -> hw audio vol=%d muted=%v (db=%.2f client=%q)\n",
		req.pct, req.muted, req.db, req.client)
}

func shouldApplyAirPlayVolume(meta airplay.Metadata) bool {
	if !meta.Active || !meta.HasVolume {
		return false
	}
	raw := strings.TrimSpace(meta.RawAgent)
	if raw == "" || raw == "AirPlay/550.10" || raw == "AirPlay/320.20" {
		return false
	}
	lowAgent := strings.ToLower(raw)
	if meta.ClientIP == "192.168.0.13" ||
		strings.Contains(lowAgent, "cliairplay") ||
		strings.Contains(lowAgent, "musicassistant") ||
		strings.Contains(lowAgent, "airplay2caster") {
		return false
	}
	return strings.HasPrefix(lowAgent, "airplay/") ||
		strings.HasPrefix(lowAgent, "itunes/") ||
		strings.HasPrefix(lowAgent, "mediaremotetv")
}

func (a *daemonPolicyAdapter) UpdateAirPlayMetadata(meta airplay.Metadata) {
	var apply bool
	a.playbackMu.Lock()
	a.airplayMeta = meta
	if !meta.Active {
		a.airplayVolApplied = false
	}
	highPriority := a.priorityLevel == "high" && (a.priorityExpires.IsZero() || time.Now().Before(a.priorityExpires))
	if !highPriority && shouldApplyAirPlayVolume(meta) && (!a.airplayVolApplied || a.lastAirPlayVolPct != meta.VolumePercent || a.lastAirPlayMuted != meta.Muted) {
		a.airplayVolApplied = true
		a.lastAirPlayVolPct = meta.VolumePercent
		a.lastAirPlayMuted = meta.Muted
		apply = true
	}
	a.playbackMu.Unlock()

	if apply && a.engine != nil {
		a.enqueueAirPlayVolume(airplayVolumeRequest{
			pct:    meta.VolumePercent,
			muted:  meta.Muted,
			db:     meta.VolumeDB,
			client: meta.ClientName,
		})
	}
	a.notifyHardwareAudioChanged()
}

func (a *daemonPolicyAdapter) SetPlaybackPriority(priority, owner, label string, ttlSec int) error {
	if priority == "normal" {
		return a.ClearPlaybackPriority(true)
	}
	if ttlSec <= 0 {
		ttlSec = 420
	}
	now := time.Now()
	exp := now.Add(time.Duration(ttlSec) * time.Second)
	a.playbackMu.Lock()
	wasAirPlay := a.airplayActive.Swap(false) || a.airplayMeta.Active
	if wasAirPlay {
		a.airplayMeta.Active = false
		a.airplayMeta.Title = ""
		a.airplayMeta.Artist = ""
		a.airplayMeta.ClientName = ""
	}
	a.priorityGen++
	gen := a.priorityGen
	if a.priorityTimer != nil {
		a.priorityTimer.Stop()
	}
	a.priorityLevel = "high"
	a.priorityOwner = owner
	a.priorityLabel = label
	a.prioritySetAt = now
	a.priorityExpires = exp
	a.priorityTimer = time.AfterFunc(time.Duration(ttlSec)*time.Second, func() {
		a.playbackMu.Lock()
		changed := a.priorityGen == gen && a.priorityLevel != ""
		if changed {
			a.priorityLevel = ""
			a.priorityOwner = ""
			a.priorityLabel = ""
			a.priorityExpires = time.Time{}
			a.priorityTimer = nil
		}
		a.playbackMu.Unlock()
		if changed {
			a.notifyHardwareAudioChanged()
		}
	})
	a.playbackMu.Unlock()

	// Ensure speaker switches to Wi-Fi and preempts any regular AirPlay, BT, Cast, or PTT session.
	if wasAirPlay && runtime.GOOS == "linux" && shairportSyncRunning() && !airPlayReceiverBlocked() {
		fmt.Println("high-priority playback: resetting active AirPlay session so high-priority audio can connect")
		stopShairportSyncAndWait(500 * time.Millisecond)
		startShairportSync()
		go func() {
			time.Sleep(600 * time.Millisecond)
			a.refreshAirPlayMDNS()
		}()
	}
	stopCastShell()
	if sink := a.btSink.Load(); sink != nil {
		sink.SuspendActiveStream()
	}
	if a.a2dp != nil {
		a.a2dp.ForceStop()
	}
	if a.engine != nil && a.engine.HardwareAudioStatus().Source != "wifi" {
		src := "wifi"
		_, _ = a.engine.UpdateHardwareAudio(control.HardwareAudioUpdate{
			Source:         &src,
			BypassPriority: true,
		})
	}
	a.notifyHardwareAudioChanged()
	return nil
}

func (a *daemonPolicyAdapter) ClearPlaybackPriority(force bool) error {
	a.playbackMu.Lock()
	if a.priorityTimer != nil {
		a.priorityTimer.Stop()
		a.priorityTimer = nil
	}
	a.priorityGen++
	a.priorityLevel = ""
	a.priorityOwner = ""
	a.priorityLabel = ""
	a.priorityExpires = time.Time{}
	a.playbackMu.Unlock()
	a.notifyHardwareAudioChanged()
	return nil
}

func (a *daemonPolicyAdapter) onAirPlaySessionStop(wasActive bool) {
	a.playbackMu.Lock()
	a.airplayMeta.Active = false
	a.airplayMeta.Title = ""
	a.airplayMeta.Artist = ""
	a.airplayMeta.ClientName = ""
	shouldClear := wasActive && a.priorityLevel == "high" && !a.prioritySetAt.IsZero() && time.Since(a.prioritySetAt) > 15*time.Second
	if shouldClear {
		if a.priorityTimer != nil {
			a.priorityTimer.Stop()
			a.priorityTimer = nil
		}
		a.priorityGen++
		a.priorityLevel = ""
		a.priorityOwner = ""
		a.priorityLabel = ""
		a.priorityExpires = time.Time{}
	}
	a.playbackMu.Unlock()
	a.notifyHardwareAudioChanged()
}

func (a *daemonPolicyAdapter) OnBluetoothAvailable(enabled bool) {
	if runtime.GOOS != "linux" {
		return
	}
	notifyChanged := false
	defer func() {
		if notifyChanged {
			a.notifyHardwareAudioChanged()
		}
	}()

	a.btMu.Lock()
	a.btEnabled.Store(enabled)

	sink := a.btSink.Load()
	running := false
	if a.btDone != nil {
		select {
		case <-a.btDone:
		default:
			running = sink != nil
		}
	}
	if running {
		_ = sink.SetEnabled(enabled)
		if enabled {
			if cur, _ := a.btState.Load().(string); cur != "starting" {
				a.btState.Store("ready")
			}
		} else {
			a.btState.Store("disabled")
		}
		a.btMu.Unlock()
		notifyChanged = true
		return
	}
	if !enabled {
		if a.a2dp == nil || !bluetoothDriverPresent() {
			a.btState.Store("unavailable")
		} else {
			a.btState.Store("disabled")
		}
		a.btMu.Unlock()
		notifyChanged = true
		return
	}
	if a.a2dp == nil || !bluetoothDriverPresent() {
		fmt.Fprintf(os.Stderr, "bluetooth unavailable: driver/a2dp missing (a2dp=%v)\n", a.a2dp != nil)
		a.btState.Store("unavailable")
		a.btMu.Unlock()
		notifyChanged = true
		return
	}
	a.btState.Store("starting")
	go a.notifyHardwareAudioChanged()

	if err := ensureBluetoothDriver(); err != nil {
		fmt.Fprintf(os.Stderr, "bluetooth unavailable: %v\n", err)
		a.btState.Store("unavailable")
		a.btMu.Unlock()
		notifyChanged = true
		return
	}
	name := readSpeakerDisplayName()
	a.btPinMu.Lock()
	pinEnabled, pin := a.btPinEnabled, a.btPin
	a.btPinMu.Unlock()
	initVol := 85
	if a.engine != nil {
		initVol = a.engine.HardwareAudioStatus().Volume
	}
	btCtx := a.ctx
	if btCtx == nil {
		btCtx = context.Background()
	}
	done := make(chan struct{})
	proxySock := ""
	if _, err := os.Stat(btProxyBinPath); err == nil {
		proxySock = btProxySocketPath
	}
	sink = bluetooth.NewUserChannelSink(bluetooth.UserChannelConfig{
		DevID:           0,
		ProxySocketPath: proxySock,
		Name:            name,
		KeyStorePath:    "/system/chrome/rw/bt-keys.json",
		Codecs:          bluetooth.A2DPCodecRegistry{},
		OnPCM:           a.a2dp.OnPCM,
		OnState:         a.a2dp.OnStreamState,
		OnVolume:        a.enqueueBluetoothVolume,
		OnPeerChange: func(connected bool, peerName, peerAddr, localAddr string) {
			a.btPeerMu.Lock()
			changed := a.btPeerConnected != connected ||
				a.btPeerName != peerName ||
				a.btPeerAddr != peerAddr ||
				(localAddr != "" && a.btLocalAddr != localAddr)
			a.btPeerConnected = connected
			a.btPeerName = peerName
			a.btPeerAddr = peerAddr
			if localAddr != "" {
				a.btLocalAddr = localAddr
			}
			a.btPeerMu.Unlock()
			if changed {
				a.notifyHardwareAudioChanged()
			}
		},
		InitialVolume: initVol,
		Discoverable:  a.btGuestPairing.Load(),
		PinEnabled:    pinEnabled,
		Pin:           pin,
	})
	a.btSink.Store(sink)
	a.btDone = done
	a.btMu.Unlock()
	go func() {
		defer func() {
			a.btSink.CompareAndSwap(sink, nil)
			close(done)
		}()
		err := sink.Serve(btCtx, func() {
			if btCtx.Err() == nil {
				if a.btEnabled.Load() {
					a.btState.Store("ready")
				} else {
					a.btState.Store("disabled")
				}
				a.notifyHardwareAudioChanged()
			}
			fmt.Fprintf(os.Stderr, "bluetooth user-channel A2DP active on hci0 (name=%q, discoverable=%t, pin_enabled=%t)\n",
				name, a.btGuestPairing.Load(), pinEnabled)
		})
		if btCtx.Err() != nil {
			a.btState.Store("disabled")
		} else {
			a.btState.Store("failed")
			fmt.Fprintln(os.Stderr, "bluetooth user-channel service exited:", err)
		}
		a.notifyHardwareAudioChanged()
	}()
}

// WaitBluetoothShutdown waits briefly during daemon teardown so sink.Serve can complete
// stack.Shutdown() cleanly without dropping bt-hci-proxy.
func (a *daemonPolicyAdapter) WaitBluetoothShutdown(timeout time.Duration) {
	if a == nil {
		return
	}
	a.btMu.Lock()
	done := a.btDone
	a.btMu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func ensureBluetoothDriver() error {
	if _, err := os.Stat("/sys/class/bluetooth/hci0"); err != nil {
		if runtime.GOOS != "linux" {
			return errors.New("bluetooth driver only supported on linux")
		}
		if _, err := os.Stat(btDriverModulePath); err != nil {
			return fmt.Errorf("missing %s: %w", btDriverModulePath, err)
		}
		args := []string{
			"insmod", btDriverModulePath,
			"fw_name=mrvl/sd8887_bt_a2_new.bin",
			"bt_fw_serial=0",
		}
		if macRaw, err := os.ReadFile("/sys/class/net/wlan0/address"); err == nil {
			parts := strings.Split(strings.TrimSpace(string(macRaw)), ":")
			if len(parts) == 6 {
				if last, err := strconv.ParseUint(parts[5], 16, 8); err == nil {
					parts[5] = fmt.Sprintf("%02x", (last+1)%256)
					args = append(args, "bt_mac="+strings.Join(parts, ":"))
				}
			}
		}
		if out, err := exec.Command("/bin/busybox", args...).CombinedOutput(); err != nil {
			// Module might already be loading/loaded; check hci0 below before failing.
			fmt.Fprintf(os.Stderr, "bt driver insmod output: %v (%s)\n", err, strings.TrimSpace(string(out)))
		}
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			if _, err := os.Stat("/sys/class/bluetooth/hci0"); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if _, err := os.Stat("/sys/class/bluetooth/hci0"); err != nil {
			return errors.New("hci0 did not appear after insmod bt8xxx.ko")
		}
	}
	if _, err := os.Stat(btProxyBinPath); err == nil {
		if exec.Command("/bin/busybox", "pidof", "bt-hci-proxy").Run() != nil {
			_ = os.Remove(btProxySocketPath)
			_ = exec.Command("/bin/busybox", "sh", "-c",
				fmt.Sprintf("/bin/busybox setsid %s -dev 0 -socket %s >/tmp/bt-hci-proxy.log 2>&1 </dev/null &", btProxyBinPath, btProxySocketPath),
			).Run()
		}
		for deadline := time.Now().Add(2500 * time.Millisecond); time.Now().Before(deadline); {
			if _, err := os.Stat(btProxySocketPath); err == nil {
				return nil
			}
			time.Sleep(100 * time.Millisecond)
		}
		return fmt.Errorf("bt-hci-proxy socket %s did not appear within 2.5s", btProxySocketPath)
	}
	return nil
}

func readSpeakerDisplayName() string {
	if raw, err := os.ReadFile("/system/chrome/rw/device_name"); err == nil {
		firstLine := strings.TrimSpace(strings.SplitN(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n", 2)[0])
		if firstLine != "" {
			return firstLine
		}
	}
	const confPath = "/system/chrome/rw/runtime/shairport-sync.conf"
	if data, err := os.ReadFile(confPath); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "name =") {
				parts := strings.SplitN(trimmed, "\"", 3)
				if len(parts) >= 2 && strings.TrimSpace(parts[1]) != "" {
					return strings.TrimSpace(parts[1])
				}
			}
		}
	}
	if data, err := os.ReadFile("/system/chrome/rw/device_id"); err == nil {
		if id := strings.TrimSpace(string(data)); id != "" {
			return id
		}
	}
	return "Lithe Speaker"
}
