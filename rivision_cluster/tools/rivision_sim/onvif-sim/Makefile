# ONVIF Simulator Makefile

.PHONY: build clean help

# 默认目标
build:
	go build -o bin/onvif-sim .

# 清理
clean:
	rm -f bin/onvif-sim

# 运行
run:
	go run . -verbose

help:
	@echo "ONVIF Simulator 编译"
	@echo ""
	@echo "目标:"
	@echo "  build        - 编译 x86_64"
	@echo "  run          - 直接运行"
	@echo "  clean        - 清理"
