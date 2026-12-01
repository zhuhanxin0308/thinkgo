package framework

// NamesakeService 与根包的测试服务同名，导入路径决定它的类型身份。
type NamesakeService struct{}

func (*NamesakeService) Register() {}
