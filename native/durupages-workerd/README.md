# durupages-workerd

공식 workerd 릴리스에 요청별 **CPU 시간 측정과 제한**을 더한 빌드입니다. workerd 에는 이를 위한 자리
(`LimitEnforcer`)가 있지만 공개된 서버는 비워 두었습니다. 메모리 제한은 공식 릴리스가 제공하므로 패치하지 않습니다.

| 파일 | 내용 |
|---|---|
| [patches/0001-cpu-time.patch](patches/0001-cpu-time.patch) | 패치 전체 |
| [build.sh](build.sh) | 소스를 받아 패치하고 빌드. 결과는 `bin/workerd-<arch>` |

workerd 버전은 저장소 루트 `Dockerfile` 의 `WORKERD_VERSION` 을 따릅니다.

## 동작

- **측정:** JavaScript 가 실행되는 구간마다 그 스레드의 CPU 시간을 더합니다. isolate lock 을 쥔 동안만 재므로 동시
  요청이 섞이지 않습니다. 결과는 tail event 의 `cpuTime` 으로 나옵니다(ms, 소수점 포함). `wallTime` 도 실제 값입니다.
- **제한:** 환경 변수 `DURUPAGES_CPU_LIMIT_MS`(0 또는 없음 = 제한 없음). 한도에 이르면 감시 스레드가 V8 의
  `TerminateExecution()` 을 불러 무한 루프도 멈춥니다. 그 요청만 500 으로 끝나고 outcome 은 `exceededCpu` 입니다.
  isolate 는 그대로 남아 다른 요청을 계속 처리합니다.
- **포함되지 않는 것:** 모듈 최상위 코드의 실행, V8 의 백그라운드 스레드(GC, JIT 컴파일), JavaScript 밖의 I/O 처리.

공식 바이너리로 실행해도 나머지는 같습니다. `cpuTime` 이 0 이고 CPU 제한이 적용되지 않을 뿐입니다.

## 버전 올리기

1. `Dockerfile` 의 `WORKERD_VERSION` 을 바꾸고 `./build.sh` 를 실행합니다.
2. 패치가 적용되지 않으면 `.build/workerd-<version>` 에서 고친 뒤
   `git add -N . && git diff > ../../patches/0001-cpu-time.patch` 로 다시 만듭니다.
3. 시험합니다.
   `DURUPAGES_WORKERD_BIN=$PWD/bin/workerd-amd64 DURUPAGES_WORKERD_NATIVE=1 go test ../../pkg/runtime/workerdruntime`
4. "Build worker image" 워크플로를 revision 1 로 실행합니다.
