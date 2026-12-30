package operational

import "errors"

// ErrDrain 表示流量已经切离，请求等待现有工作自行完成，区别于普通限时停机。
var ErrDrain = errors.New("等待在途工作完成")
