package remote

// Linux ioctl 编号中方向字段的取值（_IOC_READ）。
const iocRead = 2

// ior 构造只读 ioctl 编号，等价于 C 宏 _IOR(type, nr, size)：
// dir<<30 | size<<16 | type<<8 | nr。
func ior(typ, nr, size uintptr) uintptr {
	return iocRead<<30 | size<<16 | typ<<8 | nr
}

// eviocgbit 构造 EVIOCGBIT 编号，用于读取 evType 类别的能力位图。
// 等价于 C 宏 EVIOCGBIT(ev, len) = _IOC(_IOC_READ, 'E', 0x20 + ev, len)。
func eviocgbit(evType, size uintptr) uintptr {
	return ior('E', 0x20+evType, size)
}

// eviocgname 构造 EVIOCGNAME 编号，用于读取设备名称字符串。
// 等价于 C 宏 EVIOCGNAME(len) = _IOC(_IOC_READ, 'E', 0x06, len)。
func eviocgname(size uintptr) uintptr {
	return ior('E', 0x06, size)
}
