package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/plugins/pkg/ns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"

	"github.com/k8snetworkplumbingwg/rdma-cni/pkg/cache"
	cacheMocks "github.com/k8snetworkplumbingwg/rdma-cni/pkg/cache/mocks"
	"github.com/k8snetworkplumbingwg/rdma-cni/pkg/rdma"
	rdmaMocks "github.com/k8snetworkplumbingwg/rdma-cni/pkg/rdma/mocks"
	rdmaTypes "github.com/k8snetworkplumbingwg/rdma-cni/pkg/types"
)

func generateNetConfCmdDel(netName string) rdmaTypes.RdmaNetConf {
	return rdmaTypes.RdmaNetConf{
		NetConf: types.NetConf{
			CNIVersion:    "0.4.0",
			Name:          netName,
			Type:          "rdma",
			Capabilities:  nil,
			IPAM:          types.IPAM{},
			DNS:           types.DNS{},
			RawPrevResult: nil,
			PrevResult:    nil,
		},
		DeviceID: "",
	}
}

func generateNetConfCmdAdd(netName, cIfname, deviceID, rdmaDevName string) rdmaTypes.RdmaNetConf {
	prevResult := current.Result{
		CNIVersion: "0.4.0",
		Interfaces: []*current.Interface{{
			Name:    cIfname,
			Mac:     "42:86:24:84:4f:b1",
			Sandbox: "/proc/1/ns/net",
		}},
		IPs:    nil,
		Routes: nil,
		DNS:    types.DNS{},
	}
	bytes, _ := json.Marshal(prevResult)
	var raw map[string]interface{}
	_ = json.Unmarshal(bytes, &raw)

	return rdmaTypes.RdmaNetConf{
		NetConf: types.NetConf{
			CNIVersion:    "0.4.0",
			Name:          netName,
			Type:          "rdma",
			Capabilities:  nil,
			IPAM:          types.IPAM{},
			DNS:           types.DNS{},
			RawPrevResult: raw,
			PrevResult:    nil,
		},
		DeviceID: deviceID,
		Args:     rdmaTypes.CNIArgs{CNI: rdmaTypes.RdmaCNIArgs{RDMADeviceName: rdmaDevName}},
	}
}

func generateArgs(nsPath, cid, cIfname string, netconf *rdmaTypes.RdmaNetConf) skel.CmdArgs {
	bytes, _ := json.Marshal(*netconf)
	return skel.CmdArgs{
		ContainerID: cid,
		Netns:       nsPath,
		IfName:      cIfname,
		Args:        "",
		Path:        "",
		StdinData:   bytes,
	}
}

func generateRdmaNetState(deviceID, sanboxRdmaDev, containerRdmaDev string) rdmaTypes.RdmaNetState {
	state := rdmaTypes.NewRdmaNetState()
	state.DeviceID = deviceID
	state.SandboxRdmaDevName = sanboxRdmaDev
	state.ContainerRdmaDevName = containerRdmaDev
	return state
}

type dummyNetNs struct {
	fd   uintptr
	path string
}

func (dns *dummyNetNs) Fd() uintptr {
	return dns.fd
}

func (dns *dummyNetNs) Do(toRun func(ns.NetNS) error) error {
	return toRun(&dummyNetNs{fd: 19, path: "dummy/path"})
}

func (dns *dummyNetNs) Set() error {
	return nil
}

func (dns *dummyNetNs) Path() string {
	return dns.path
}

func (dns *dummyNetNs) Close() error {
	return nil
}

type dummyNsMananger struct {
}

func (nsm *dummyNsMananger) GetNS(nspath string) (ns.NetNS, error) {
	return &dummyNetNs{path: nspath, fd: 17}, nil
}

func (nsm *dummyNsMananger) GetCurrentNS() (ns.NetNS, error) {
	return &dummyNetNs{path: "/proc/2/ns/net", fd: 17}, nil
}

var _ = Describe("Main", func() {
	var (
		plugin         rdmaCniPlugin
		dummyNsMgr     dummyNsMananger
		rdmaMgrMock    rdmaMocks.MockManager
		stateCacheMock cacheMocks.MockStateCache
		t              GinkgoTInterface
	)

	JustBeforeEach(func() {
		rdmaMgrMock = rdmaMocks.MockManager{}
		dummyNsMgr = dummyNsMananger{}
		stateCacheMock = cacheMocks.MockStateCache{}
		t = GinkgoT()
		plugin = rdmaCniPlugin{
			rdmaManager: &rdmaMgrMock,
			stateCache:  &stateCacheMock,
			nsManager:   &dummyNsMgr,
		}
	})

	Describe("Test ensureRdmaSystemMode()", func() {

		Context("Bad flows", func() {
			It("Should error out if rdma system namespace mode is not exclusive", func() {
				rdmaMgrMock.On("GetSystemRdmaMode").Return(rdma.RdmaSysModeShared, nil)
				err := plugin.ensureRdmaSystemMode()
				Expect(err).To(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
			})
			It("Should error out on failure to get rdma system namespace mode", func() {
				retErr := fmt.Errorf("error")
				rdmaMgrMock.On("GetSystemRdmaMode").Return("", retErr)
				err := plugin.ensureRdmaSystemMode()
				Expect(err).To(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
			})
		})
		Context("Good flow", func() {
			It("Should succeed if rdma system namespace mode is exclusive", func() {
				rdmaMgrMock.On("GetSystemRdmaMode").Return(rdma.RdmaSysModeExclusive, nil)
				Expect(plugin.ensureRdmaSystemMode()).To(Succeed())
				rdmaMgrMock.AssertExpectations(t)
			})
		})
	})

	Describe("Test moveRdmaDevToNs()", func() {

		Context("Good flow", func() {
			It("Should succeed and move RDMA device to given namespace", func() {
				rdmaDev := "mlx5_5"
				nsPath := "/proc/666/ns/net"
				containerNs, _ := dummyNsMgr.GetNS(nsPath)
				rdmaMgrMock.On("MoveRdmaDevToNs", rdmaDev, containerNs).Return(nil)
				Expect(plugin.moveRdmaDevToNs(rdmaDev, nsPath)).To(Succeed())
				rdmaMgrMock.AssertExpectations(t)
			})
		})
		Context("Bad flow", func() {
			It("Should fail", func() {
				retErr := fmt.Errorf("error occurred")
				rdmaMgrMock.On(
					"MoveRdmaDevToNs",
					mock.AnythingOfType("string"),
					mock.AnythingOfType("*main.dummyNetNs")).Return(retErr)
				err := plugin.moveRdmaDevToNs("mlx5_5", "/proc/666/ns/net")
				Expect(err).To(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
			})
		})
	})

	Describe("Test moveRdmaDevFromNs()", func() {

		Context("Good flow", func() {
			It("Should succeed and move RDMA device to current namespace", func() {
				rdmaDev := "mlx5_5"
				nsPath := "/proc/666/ns/net"
				currNs, _ := dummyNsMgr.GetCurrentNS()
				rdmaMgrMock.On("MoveRdmaDevToNs", rdmaDev, currNs).Return(nil)
				Expect(plugin.moveRdmaDevFromNs(rdmaDev, nsPath)).To(Succeed())
				rdmaMgrMock.AssertExpectations(t)
			})
		})
		Context("Bad flow", func() {
			It("Should fail", func() {
				retErr := fmt.Errorf("error occurred")
				rdmaMgrMock.On("MoveRdmaDevToNs",
					mock.AnythingOfType("string"),
					mock.AnythingOfType("*main.dummyNetNs")).Return(retErr)
				err := plugin.moveRdmaDevFromNs("mlx5_5", "/proc/666/ns/net")
				Expect(err).To(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
			})
		})
	})

	Describe("Test CmdAdd()", func() {
		Context("Valid configuration provided", func() {
			It("Should succeed and move Rdma device associated with provided PCI DeviceID to Namespace", func() {
				pciDev := "0000:04:00.5"
				netName := "rdma-net"
				origRdmaDev := "mlx5_4"
				cIfname := "net1"
				rdmaDev := rdmaDevPrefix + cIfname
				cid := "a1b2c3d4e5f6"
				cnsPath := "/proc/12444/ns/net"
				cns, _ := dummyNsMgr.GetNS(cnsPath)
				netconf := generateNetConfCmdAdd(netName, cIfname, pciDev, "")
				args := generateArgs(cnsPath, cid, cIfname, &netconf)
				rdmaMgrMock.On("GetSystemRdmaMode").Return(rdma.RdmaSysModeExclusive, nil)
				rdmaMgrMock.On("GetRdmaDevsForPciDev", pciDev).Return([]string{origRdmaDev}, nil)
				moveCall := rdmaMgrMock.On("MoveRdmaDevToNs", origRdmaDev, cns).Return(nil).Once()
				rdmaMgrMock.On("SetRdmaDevName", origRdmaDev, rdmaDev).Return(nil).Once().NotBefore(moveCall)
				stateCacheMock.On("GetStateRef", netName, cid, cIfname).Return(cache.StateRef("some-ref"))
				expectedState := generateRdmaNetState(pciDev, origRdmaDev, rdmaDev)
				stateCacheMock.On("Save", mock.AnythingOfType("cache.StateRef"), &expectedState).Return(nil)
				err := plugin.CmdAdd(&args)
				Expect(err).ToNot(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
				stateCacheMock.AssertExpectations(t)
			})
			It("Should succeed and move Rdma device associated with auxiliary device DeviceID to Namespace", func() {
				auxDev := "mlx5_core.sf.6"
				netName := "rdma-net"
				origRdmaDev := "mlx5_6"
				cIfname := "net2"
				rdmaDev := rdmaDevPrefix + cIfname
				cid := "a6b5c4d3e2f1"
				cnsPath := "/proc/11142/ns/net"
				cns, _ := dummyNsMgr.GetNS(cnsPath)
				netconf := generateNetConfCmdAdd(netName, cIfname, auxDev, "")
				args := generateArgs(cnsPath, cid, cIfname, &netconf)
				rdmaMgrMock.On("GetSystemRdmaMode").Return(rdma.RdmaSysModeExclusive, nil)
				rdmaMgrMock.On("GetRdmaDevsForAuxDev", auxDev).Return([]string{origRdmaDev}, nil)
				moveCall := rdmaMgrMock.On("MoveRdmaDevToNs", origRdmaDev, cns).Return(nil).Once()
				rdmaMgrMock.On("SetRdmaDevName", origRdmaDev, rdmaDev).Return(nil).Once().NotBefore(moveCall)
				stateCacheMock.On("GetStateRef", netName, cid, cIfname).Return(cache.StateRef("some-ref"))
				expectedState := generateRdmaNetState(auxDev, origRdmaDev, rdmaDev)
				stateCacheMock.On("Save", mock.AnythingOfType("cache.StateRef"), &expectedState).Return(nil)
				err := plugin.CmdAdd(&args)
				Expect(err).ToNot(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
				stateCacheMock.AssertExpectations(t)
			})
			It("Should succeed and rename RDMA device in container namespace with custom rdmaDeviceName", func() {
				pciDev := "0000:04:00.5"
				netName := "sriov-rdma-net"
				origRdmaDev := "mlx5_4"
				customRdmaDev := "rdma_r1"
				cIfname := "net1"
				cid := "a1b2c3d4e5f6"
				cnsPath := "/proc/12444/ns/net"
				cns, _ := dummyNsMgr.GetNS(cnsPath)
				netconf := generateNetConfCmdAdd(netName, cIfname, pciDev, customRdmaDev)
				args := generateArgs(cnsPath, cid, cIfname, &netconf)
				rdmaMgrMock.On("GetSystemRdmaMode").Return(rdma.RdmaSysModeExclusive, nil)
				rdmaMgrMock.On("GetRdmaDevsForPciDev", pciDev).Return([]string{origRdmaDev}, nil)
				moveCall := rdmaMgrMock.On("MoveRdmaDevToNs", origRdmaDev, cns).Return(nil).Once()
				renameCall := rdmaMgrMock.On("SetRdmaDevName", origRdmaDev, customRdmaDev).
					Return(nil).Once().NotBefore(moveCall)
				stateCacheMock.On("GetStateRef", netName, cid, cIfname).Return(cache.StateRef("some-ref"))
				expectedState := generateRdmaNetState(pciDev, origRdmaDev, customRdmaDev)
				stateCacheMock.On("Save", mock.AnythingOfType("cache.StateRef"), &expectedState).
					Return(nil).Once().NotBefore(renameCall)

				err := plugin.CmdAdd(&args)
				Expect(err).ToNot(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
				stateCacheMock.AssertExpectations(t)
			})
			It("Should not rename RDMA device when custom rdmaDeviceName equals original name", func() {
				pciDev := "0000:04:00.5"
				netName := "rdma-net"
				origRdmaDev := "mlx5_4"
				cIfname := "net1"
				cid := "a1b2c3d4e5f6"
				cnsPath := "/proc/12444/ns/net"
				cns, _ := dummyNsMgr.GetNS(cnsPath)
				netconf := generateNetConfCmdAdd(netName, cIfname, pciDev, origRdmaDev)
				args := generateArgs(cnsPath, cid, cIfname, &netconf)
				rdmaMgrMock.On("GetSystemRdmaMode").Return(rdma.RdmaSysModeExclusive, nil)
				rdmaMgrMock.On("GetRdmaDevsForPciDev", pciDev).Return([]string{origRdmaDev}, nil)
				rdmaMgrMock.On("MoveRdmaDevToNs", origRdmaDev, cns).Return(nil).Once()
				stateCacheMock.On("GetStateRef", netName, cid, cIfname).Return(cache.StateRef("some-ref"))
				expectedState := generateRdmaNetState(pciDev, origRdmaDev, origRdmaDev)
				stateCacheMock.On("Save", mock.AnythingOfType("cache.StateRef"), &expectedState).Return(nil).Once()

				err := plugin.CmdAdd(&args)
				Expect(err).ToNot(HaveOccurred())
				rdmaMgrMock.AssertNotCalled(t, "SetRdmaDevName", mock.Anything, mock.Anything)
				rdmaMgrMock.AssertExpectations(t)
				stateCacheMock.AssertExpectations(t)
			})
		})
		Context("Bad flows", func() {
			It("Should fail on invalid rdmaDeviceName before moving RDMA device", func() {
				pciDev := "0000:04:00.5"
				netName := "rdma-net"
				origRdmaDev := "mlx5_4"
				cIfname := "net1"
				for _, badName := range []string{strings.Repeat("a", maxRdmaDevNameLen+1), "invalid/name"} {
					netconf := generateNetConfCmdAdd(netName, cIfname, pciDev, badName)
					args := generateArgs("/proc/12444/ns/net", "cid", cIfname, &netconf)
					rdmaMgrMock.On("GetSystemRdmaMode").Return(rdma.RdmaSysModeExclusive, nil)
					rdmaMgrMock.On("GetRdmaDevsForPciDev", pciDev).Return([]string{origRdmaDev}, nil)

					err := plugin.CmdAdd(&args)
					Expect(err).To(MatchError(ContainSubstring("invalid RDMA device name")))
				}
				rdmaMgrMock.AssertNotCalled(t, "MoveRdmaDevToNs", mock.Anything, mock.Anything)
				stateCacheMock.AssertNotCalled(t, "Save", mock.Anything, mock.Anything)
			})
			It("Should move RDMA device back to default namespace when rename in container fails", func() {
				pciDev := "0000:04:00.5"
				netName := "rdma-net"
				origRdmaDev := "mlx5_4"
				customRdmaDev := "rdma_r1"
				cIfname := "net1"
				cnsPath := "/proc/12444/ns/net"
				cns, _ := dummyNsMgr.GetNS(cnsPath)
				currNs, _ := dummyNsMgr.GetCurrentNS()
				netconf := generateNetConfCmdAdd(netName, cIfname, pciDev, customRdmaDev)
				args := generateArgs(cnsPath, "cid", cIfname, &netconf)
				renameErr := errors.New("rename failed")
				rdmaMgrMock.On("GetSystemRdmaMode").Return(rdma.RdmaSysModeExclusive, nil)
				rdmaMgrMock.On("GetRdmaDevsForPciDev", pciDev).Return([]string{origRdmaDev}, nil)
				rdmaMgrMock.On("MoveRdmaDevToNs", origRdmaDev, cns).Return(nil).Once()
				rdmaMgrMock.On("SetRdmaDevName", origRdmaDev, customRdmaDev).Return(renameErr).Once()
				rdmaMgrMock.On("MoveRdmaDevToNs", origRdmaDev, currNs).Return(nil).Once()

				err := plugin.CmdAdd(&args)
				Expect(err).To(MatchError(ContainSubstring("rename failed")))
				Expect(errors.Is(err, renameErr)).To(BeTrue())
				stateCacheMock.AssertNotCalled(t, "Save", mock.Anything, mock.Anything)
				rdmaMgrMock.AssertExpectations(t)
			})
			It("Should restore original name and move RDMA device back when cache Save fails", func() {
				pciDev := "0000:04:00.5"
				netName := "rdma-net"
				origRdmaDev := "mlx5_4"
				customRdmaDev := "rdma_r1"
				cIfname := "net1"
				cnsPath := "/proc/12444/ns/net"
				cns, _ := dummyNsMgr.GetNS(cnsPath)
				currNs, _ := dummyNsMgr.GetCurrentNS()
				netconf := generateNetConfCmdAdd(netName, cIfname, pciDev, customRdmaDev)
				args := generateArgs(cnsPath, "cid", cIfname, &netconf)
				saveErr := errors.New("cache save failed")
				rdmaMgrMock.On("GetSystemRdmaMode").Return(rdma.RdmaSysModeExclusive, nil)
				rdmaMgrMock.On("GetRdmaDevsForPciDev", pciDev).Return([]string{origRdmaDev}, nil)
				moveCall := rdmaMgrMock.On("MoveRdmaDevToNs", origRdmaDev, cns).Return(nil).Once()
				rdmaMgrMock.On("SetRdmaDevName", origRdmaDev, customRdmaDev).Return(nil).Once().NotBefore(moveCall)
				restoreRenameCall := rdmaMgrMock.On("SetRdmaDevName", customRdmaDev, origRdmaDev).Return(nil).Once()
				rdmaMgrMock.On("MoveRdmaDevToNs", origRdmaDev, currNs).Return(nil).Once().NotBefore(restoreRenameCall)
				stateCacheMock.On("GetStateRef", netName, mock.Anything, cIfname).Return(cache.StateRef("some-ref"))
				stateCacheMock.On("Save", mock.AnythingOfType("cache.StateRef"), mock.Anything).Return(saveErr).Once()

				err := plugin.CmdAdd(&args)
				Expect(err).To(MatchError(saveErr))
				rdmaMgrMock.AssertExpectations(t)
				stateCacheMock.AssertExpectations(t)
			})
		})
	})

	Describe("Test CmdDel()", func() {
		It("removes cached state when the container namespace is already gone", func() {
			originalCacheDir := cache.CacheDir
			cache.CacheDir = GinkgoT().TempDir()
			DeferCleanup(func() { cache.CacheDir = originalCacheDir })
			plugin.stateCache = cache.NewStateCache()
			plugin.nsManager = nil
			plugin.rdmaManager = nil
			conf := generateNetConfCmdDel("rdma-net")
			args := generateArgs("", "container-1", "net1", &conf)
			ref := plugin.stateCache.GetStateRef(conf.Name, args.ContainerID, args.IfName)
			state := generateRdmaNetState("0000:04:00.5", "mlx5_4", "mlx5_4")
			Expect(plugin.stateCache.Save(ref, &state)).To(Succeed())

			Expect(plugin.CmdDel(&args)).To(Succeed())
			_, err := os.Stat(filepath.Join(cache.CacheDir, string(ref)))
			Expect(os.IsNotExist(err)).To(BeTrue(), "DEL must remove the cached network state")
			Expect(plugin.CmdDel(&args)).To(Succeed())
		})

		It("keeps DEL successful when cache deletion fails after the namespace is gone", func() {
			conf := generateNetConfCmdDel("rdma-cleanup-failure")
			args := generateArgs("", "container-1", "net1", &conf)
			ref := cache.StateRef("some-ref")
			stateCacheMock.On("GetStateRef", conf.Name, args.ContainerID, args.IfName).Return(ref).Once()
			stateCacheMock.On("Load", ref, mock.Anything).Return(nil).Once()
			stateCacheMock.On("Delete", ref).Return(errors.New("cache is read-only")).Once()

			Expect(plugin.CmdDel(&args)).To(Succeed(), "a cache deletion failure must not fail DEL")
			Expect(stateCacheMock.AssertExpectations(GinkgoT())).To(BeTrue(), "DEL must perform the expected cache operations")
		})

		It("keeps DEL successful when cache deletion fails after device restoration", func() {
			conf := generateNetConfCmdDel("rdma-cleanup-failure")
			args := generateArgs("/proc/12444/ns/net", "container-1", "net1", &conf)
			ref := cache.StateRef("some-ref")
			state := generateRdmaNetState("0000:04:00.5", "mlx5_4", "mlx5_4")
			stateCacheMock.On("GetStateRef", conf.Name, args.ContainerID, args.IfName).Return(ref).Once()
			stateCacheMock.On("Load", ref, mock.Anything).Return(nil).Run(func(args mock.Arguments) {
				*args.Get(1).(*rdmaTypes.RdmaNetState) = state
			}).Once()
			targetNs, err := dummyNsMgr.GetCurrentNS()
			Expect(err).NotTo(HaveOccurred(), "the restore fixture must provide the default namespace")
			rdmaMgrMock.On("MoveRdmaDevToNs", state.ContainerRdmaDevName, targetNs).Return(nil).Once()
			stateCacheMock.On("Delete", ref).Return(errors.New("cache is read-only")).Once()

			Expect(plugin.CmdDel(&args)).To(Succeed(), "a cache deletion failure must not retry an already-restored device")
			Expect(rdmaMgrMock.AssertExpectations(GinkgoT())).To(BeTrue(), "DEL must restore the device once")
			Expect(stateCacheMock.AssertExpectations(GinkgoT())).To(BeTrue(), "DEL must attempt cache cleanup after restoration")
		})

		It("preserves cached state when restoring the RDMA device fails", func() {
			conf := generateNetConfCmdDel("rdma-net")
			args := generateArgs("/proc/12444/ns/net", "container-1", "net1", &conf)
			ref := cache.StateRef("some-ref")
			state := generateRdmaNetState("0000:04:00.5", "mlx5_4", "mlx5_4")
			stateCacheMock.On("GetStateRef", conf.Name, args.ContainerID, args.IfName).Return(ref)
			stateCacheMock.On("Load", ref, mock.Anything).Return(nil).Run(func(args mock.Arguments) {
				*args.Get(1).(*rdmaTypes.RdmaNetState) = state
			})
			targetNs, err := dummyNsMgr.GetCurrentNS()
			Expect(err).NotTo(HaveOccurred(), "the restore failure fixture must provide the default namespace")
			restoreErr := errors.New("restore failed")
			rdmaMgrMock.On("MoveRdmaDevToNs", state.ContainerRdmaDevName, targetNs).Return(restoreErr)

			err = plugin.CmdDel(&args)
			Expect(err).To(MatchError(ContainSubstring("restore failed")), "DEL must report device restoration failures")
			Expect(errors.Is(err, restoreErr)).To(BeTrue(), "DEL must preserve the device restoration error chain")
			Expect(stateCacheMock.AssertNotCalled(GinkgoT(), "Delete", mock.Anything)).To(BeTrue(),
				"DEL must retain cached state when device restoration fails")
			Expect(stateCacheMock.AssertExpectations(GinkgoT())).To(BeTrue(), "DEL must perform the expected cache operations")
			Expect(rdmaMgrMock.AssertExpectations(GinkgoT())).To(BeTrue(), "DEL must attempt to restore the RDMA device")
		})

		Context("Valid configuration provided", func() {
			It("Should succeed and move Rdma device associated with PCI net device back to sandbox namespace", func() {
				pciDev := "0000:04:00.5"
				netName := "rdma-net"
				rdmaDev := "mlx5_4"
				cIfname := "net1"
				cid := "a1b2c3d4e5f6"
				cnsPath := "/proc/12444/ns/net"
				cns, _ := dummyNsMgr.GetCurrentNS()
				rdmaState := generateRdmaNetState(pciDev, rdmaDev, rdmaDev)
				netconf := generateNetConfCmdDel(netName)
				args := generateArgs(cnsPath, cid, cIfname, &netconf)
				stateCacheMock.On("GetStateRef", netName, cid, cIfname).Return(cache.StateRef("some-ref"))
				stateCacheMock.On("Load", mock.AnythingOfType("cache.StateRef"),
					mock.AnythingOfType("*types.RdmaNetState")).Return(nil).Run(func(args mock.Arguments) {
					arg := args.Get(1).(*rdmaTypes.RdmaNetState)
					*arg = rdmaState
				})
				rdmaMgrMock.On("MoveRdmaDevToNs", rdmaDev, cns).Return(nil)
				stateCacheMock.On("Delete", mock.AnythingOfType("cache.StateRef")).Return(nil)
				err := plugin.CmdDel(&args)
				Expect(err).ToNot(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
				stateCacheMock.AssertExpectations(t)
			})
			It("Should succeed and move Rdma device associated with auxiliary device back to sandbox namespace", func() {
				auxDev := "mlx5_core.sf.6"
				netName := "rdma-net"
				rdmaDev := "mlx5_6"
				cIfname := "net2"
				cid := "a1b2c3d4e5f6"
				cnsPath := "/proc/12444/ns/net"
				cns, _ := dummyNsMgr.GetCurrentNS()
				rdmaState := generateRdmaNetState(auxDev, rdmaDev, rdmaDev)
				netconf := generateNetConfCmdDel(netName)
				args := generateArgs(cnsPath, cid, cIfname, &netconf)
				stateCacheMock.On("GetStateRef", netName, cid, cIfname).Return(cache.StateRef("some-ref"))
				stateCacheMock.On("Load", mock.AnythingOfType("cache.StateRef"),
					mock.AnythingOfType("*types.RdmaNetState")).Return(nil).Run(func(args mock.Arguments) {
					arg := args.Get(1).(*rdmaTypes.RdmaNetState)
					*arg = rdmaState
				})
				rdmaMgrMock.On("MoveRdmaDevToNs", rdmaDev, cns).Return(nil)
				stateCacheMock.On("Delete", mock.AnythingOfType("cache.StateRef")).Return(nil)
				err := plugin.CmdDel(&args)
				Expect(err).ToNot(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
				stateCacheMock.AssertExpectations(t)
			})
		})
		Context("Custom RDMA device name in cache", func() {
			It("Should restore original RDMA device name in pod namespace before moving back", func() {
				pciDev := "0000:04:00.5"
				netName := "rdma-net"
				origRdmaDev := "mlx5_4"
				customRdmaDev := "rdma_r1"
				cIfname := "net1"
				cid := "a1b2c3d4e5f6"
				cnsPath := "/proc/12444/ns/net"
				currNs, _ := dummyNsMgr.GetCurrentNS()
				rdmaState := generateRdmaNetState(pciDev, origRdmaDev, customRdmaDev)
				netconf := generateNetConfCmdDel(netName)
				args := generateArgs(cnsPath, cid, cIfname, &netconf)
				stateCacheMock.On("GetStateRef", netName, cid, cIfname).Return(cache.StateRef("some-ref"))
				stateCacheMock.On("Load", mock.AnythingOfType("cache.StateRef"),
					mock.AnythingOfType("*types.RdmaNetState")).Return(nil).Run(func(args mock.Arguments) {
					*args.Get(1).(*rdmaTypes.RdmaNetState) = rdmaState
				}).Once()
				renameCall := rdmaMgrMock.On("SetRdmaDevName", customRdmaDev, origRdmaDev).Return(nil).Once()
				moveCall := rdmaMgrMock.On("MoveRdmaDevToNs", origRdmaDev, currNs).
					Return(nil).Once().NotBefore(renameCall)
				stateCacheMock.On("Delete", cache.StateRef("some-ref")).Return(nil).Once().NotBefore(moveCall)

				err := plugin.CmdDel(&args)
				Expect(err).ToNot(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
				stateCacheMock.AssertExpectations(t)
			})
			It("Should retain cached state and fail DEL when rename back in pod namespace fails", func() {
				pciDev := "0000:04:00.5"
				netName := "rdma-net"
				origRdmaDev := "mlx5_4"
				customRdmaDev := "rdma_r1"
				cIfname := "net1"
				cid := "a1b2c3d4e5f6"
				cnsPath := "/proc/12444/ns/net"
				rdmaState := generateRdmaNetState(pciDev, origRdmaDev, customRdmaDev)
				netconf := generateNetConfCmdDel(netName)
				args := generateArgs(cnsPath, cid, cIfname, &netconf)
				renameErr := errors.New("rename back failed")
				stateCacheMock.On("GetStateRef", netName, cid, cIfname).Return(cache.StateRef("some-ref"))
				stateCacheMock.On("Load", mock.AnythingOfType("cache.StateRef"),
					mock.AnythingOfType("*types.RdmaNetState")).Return(nil).Run(func(args mock.Arguments) {
					*args.Get(1).(*rdmaTypes.RdmaNetState) = rdmaState
				}).Once()
				rdmaMgrMock.On("SetRdmaDevName", customRdmaDev, origRdmaDev).Return(renameErr).Once()

				err := plugin.CmdDel(&args)
				Expect(err).To(MatchError(ContainSubstring("rename back failed")))
				Expect(errors.Is(err, renameErr)).To(BeTrue())
				rdmaMgrMock.AssertNotCalled(t, "MoveRdmaDevToNs", mock.Anything, mock.Anything)
				stateCacheMock.AssertNotCalled(t, "Delete", mock.Anything)
			})
			It("Should proceed with move back on DEL retry when device was already renamed back", func() {
				pciDev := "0000:04:00.5"
				netName := "rdma-net"
				origRdmaDev := "mlx5_4"
				customRdmaDev := "rdma_r1"
				cIfname := "net1"
				cid := "a1b2c3d4e5f6"
				cnsPath := "/proc/12444/ns/net"
				currNs, _ := dummyNsMgr.GetCurrentNS()
				rdmaState := generateRdmaNetState(pciDev, origRdmaDev, customRdmaDev)
				netconf := generateNetConfCmdDel(netName)
				args := generateArgs(cnsPath, cid, cIfname, &netconf)
				notFoundErr := fmt.Errorf("%w: %s", rdma.ErrRdmaLinkNotFound, customRdmaDev)
				stateCacheMock.On("GetStateRef", netName, cid, cIfname).Return(cache.StateRef("some-ref"))
				stateCacheMock.On("Load", mock.AnythingOfType("cache.StateRef"),
					mock.AnythingOfType("*types.RdmaNetState")).Return(nil).Run(func(args mock.Arguments) {
					*args.Get(1).(*rdmaTypes.RdmaNetState) = rdmaState
				}).Once()
				rdmaMgrMock.On("SetRdmaDevName", customRdmaDev, origRdmaDev).Return(notFoundErr).Once()
				moveCall := rdmaMgrMock.On("MoveRdmaDevToNs", origRdmaDev, currNs).Return(nil).Once()
				stateCacheMock.On("Delete", cache.StateRef("some-ref")).Return(nil).Once().NotBefore(moveCall)

				err := plugin.CmdDel(&args)
				Expect(err).ToNot(HaveOccurred())
				rdmaMgrMock.AssertExpectations(t)
				stateCacheMock.AssertExpectations(t)
			})
			It("Should restore original name best-effort and delete cache when container namespace is gone", func() {
				pciDev := "0000:04:00.5"
				netName := "rdma-net"
				origRdmaDev := "mlx5_4"
				customRdmaDev := "rdma_r1"
				cIfname := "net1"
				cid := "a1b2c3d4e5f6"
				rdmaState := generateRdmaNetState(pciDev, origRdmaDev, customRdmaDev)
				netconf := generateNetConfCmdDel(netName)
				args := generateArgs("", cid, cIfname, &netconf)
				stateCacheMock.On("GetStateRef", netName, cid, cIfname).Return(cache.StateRef("some-ref"))
				stateCacheMock.On("Load", mock.AnythingOfType("cache.StateRef"),
					mock.AnythingOfType("*types.RdmaNetState")).Return(nil).Run(func(args mock.Arguments) {
					*args.Get(1).(*rdmaTypes.RdmaNetState) = rdmaState
				}).Once()
				rdmaMgrMock.On("SetRdmaDevName", customRdmaDev, origRdmaDev).
					Return(errors.New("device not found")).Once()
				stateCacheMock.On("Delete", cache.StateRef("some-ref")).Return(nil).Once()

				err := plugin.CmdDel(&args)
				Expect(err).ToNot(HaveOccurred())
				rdmaMgrMock.AssertNotCalled(t, "MoveRdmaDevToNs", mock.Anything, mock.Anything)
				rdmaMgrMock.AssertExpectations(t)
				stateCacheMock.AssertExpectations(t)
			})
		})
		// TODO(adrian): Add additional tests to cover bad flows / different network configurations
	})

	Describe("Test parseConf()", func() {
		It("Should parse rdmaDeviceName from args.cni in netconf JSON", func() {
			conf := generateNetConfCmdAdd("rdma-net", "net1", "0000:04:00.5", "rdma_r1")
			bytes, err := json.Marshal(conf)
			Expect(err).NotTo(HaveOccurred())

			parsed, err := plugin.parseConf(bytes, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(parsed.Args.CNI.RDMADeviceName).To(Equal("rdma_r1"))
		})
	})

	Describe("Test CmdCheck()", func() {
		It("Should basically do nothing", func() {
			Expect(plugin.CmdCheck(nil)).To(Succeed())
		})
	})
})
