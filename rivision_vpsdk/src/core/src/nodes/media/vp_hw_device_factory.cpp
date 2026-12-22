#include "vp/nodes/media/vp_hw_device_factory.h"

#include "vp/nodes/media/vp_hw_software_device.h"

#ifdef VP_WITH_MPP
#include "vp/nodes/media/vp_mpp_device.h"
#endif

namespace vp_nodes {

    std::shared_ptr<vp_hw_device> vp_make_hw_device() {
        return vp_make_hw_device(true);
    }

    std::shared_ptr<vp_hw_device> vp_make_hw_device(bool prefer_hardware) {
#ifdef VP_WITH_MPP
        if (prefer_hardware) {
            // the hardware device is tried first.
            //
            // its constructor PROBES the sdk: it creates a pool of the
            // video buffer module, which is the only reliable way to know
            // whether the dma heap of the kernel and the 2d engine are
            // really there. a device that is not ready is useless, the
            // software one is then better.
            auto hardware = std::make_shared<vp_mpp_device>();
            if (hardware->ready()) {
                return hardware;
            }
        }
#else
        (void)prefer_hardware;
#endif
        return std::make_shared<vp_hw_software_device>();
    }

    vp_hw_device_kind hw_device_kind_of(const std::shared_ptr<vp_hw_device>& device) {
#ifdef VP_WITH_MPP
        if (device != nullptr && device->name() == "mpp") {
            return vp_hw_device_kind::hardware;
        }
#else
        (void)device;
#endif
        return vp_hw_device_kind::software;
    }

    bool hw_device_is_hardware(const std::shared_ptr<vp_hw_device>& device) {
        return hw_device_kind_of(device) == vp_hw_device_kind::hardware;
    }
}
