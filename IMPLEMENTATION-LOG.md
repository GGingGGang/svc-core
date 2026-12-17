# svc-core 구현 기록

## 구현 상태

- `SCH-010`: PATCH는 트랜잭션 안에서 일정 행을 잠근 뒤 현재 행과 입력 필드를 병합하고, 병합된 시작·종료 시각을 검증한다. `If-Match` revision 충돌은 412로 응답하며 같은 멱등 키의 동일 요청 재전송은 원래 응답을 재사용한다.
- `SCH-015`: 소유자 범위의 bulk delete를 제공한다. ID 하나라도 없거나 다른 사용자의 것이면 전체 요청을 거절하고, 삭제와 outbox 이벤트 기록은 원자적으로 처리한다.
- `SCH-017`: clone은 원본 ID와 override 본문을 포함한 전용 멱등 요청으로 처리한다. 원본 일정이 바뀐 뒤에도 같은 요청을 재전송하면 저장된 응답을 돌려주며, 다른 원본이나 선택을 같은 키로 재사용하면 409다. 본문은 128 KiB로 제한한다.
- `VIW-003~012`: 검색은 제목·장소의 literal substring이며 모든 조회는 사용자 범위로 제한한다. 기간 조회는 커서와 1~100 limit의 bounded 경로를 제공한다. cursor만 단독 입력, 잘못된 cursor, 필터가 바뀐 cursor는 400이다. 예전 무제한 목록 응답은 호환 목적으로 남아 있어 완전한 서버 hard cap은 아직 달성하지 않았다.
- `REM-002/003`: 일정당 리마인더는 최대 5개, offset은 0~10080분이고 중복 offset/channel은 409다. 신규 저장 채널은 Notify 내부 capability API에서 확인된 Telegram만 허용한다. 기존 push/email/none 행은 자동 삭제하지 않는다.
- `AIX-016/017`: 추출 후보는 동일 사용자의 제목과 시간 중복으로 가능한 중복을 표시하며 자동 수정·삭제하지 않는다. 새 원문은 기본 보관하지 않는다. 기존 원문은 migration으로 지우지 않으며 `cmd/cleanup-extractions`의 cutoff 기반 dry-run과 명시적 apply로 정리한다.
- `KEY-002`: Gemini `API_KEY_INVALID` 응답을 사용자 키 오류로 처리하고 공용 키로 fallback하지 않는다. 근거: [Gemini API errors](https://ai.google.dev/gemini-api/docs/generate-content/api-errors?hl=en).
- `EXT-001~005`: 일·주·월 반복은 최대 1년 또는 100회 안에서 일반 일정 행으로 구체화한다. DST 불명확 시각은 명시적으로 거절하고 존재하지 않는 월간 날짜는 건너뛴다. `this`와 `following` 변경·삭제 및 bulk delete는 시작 시각이 이미 지난 반복 회차를 보존한다. `following`은 잠금한 대상 행별로 시작 시각을 검사하여, 뒤쪽 회차가 별도로 과거로 이동된 경우에도 이를 건너뛴다. 이 규칙은 이벤트 종료가 아닌 시작 시각 기준이다. 영구 반복 generator는 사용하지 않는다.
- `EXT-006`: `GET /schedules.ics`는 사용자 범위의 제한된 기간과 최대 100개 결과를 제공하며 초과 시 413을 반환한다. RFC 5545 escaping/folding, all-day exclusive end date, UTC timed event를 지원한다.
- `EXT-007~009`: ICS preview는 파일 원문을 저장하지 않고 최대 1 MiB/100 VEVENT를 파싱하며 preview는 30분 보관한다. 업로드만으로 일정은 만들지 않는다. 지원하지 않는 속성·반복, 중복 singleton, 잘못된 parameter, 날짜/시간 오류는 항목별 issue로 표시하고 저장을 막는다. 사용자가 선택한 1~100개 유효 항목은 한 transaction에서 일정과 outbox 이벤트로 저장한다. 파일 SHA-256은 90일간 중복 경고에 사용한다. import idempotency 응답은 재전송에 재사용한다. `source=ics`를 반환한다.
- `POL-19`: 리마인더 한도와 유효 범위를 저장 서비스에서 검사한다. 기존 초과 데이터는 자동 삭제하지 않는다.
- 계정 삭제: 내부 lifecycle 요청을 멱등 처리하고 소유 일정·리마인더·추출·멱등 응답·outbox 및 ICS preview 데이터를 제거한다. 불투명 user ID tombstone은 늦은 쓰기와 이벤트 재생성을 막기 위해 유지한다.
- 알림 사전 확인: 내부 validity API는 최신 소유자·계정·상태·채널·offset·계산된 remind_at을 확인한다. revision 숫자만 바뀌었어도 알림 시각이 동일하면 최신 일정을 유효 응답에 담는다.
- 시간대/all-day: 새 일정은 IANA timezone과 고정 start_date/end_date(종료 exclusive)를 보존한다. 사용자의 표시 시간대 변경은 저장된 all-day 날짜를 재계산하지 않는다. timezone이 없는 기존 행은 UTC로 해석한다.

## 검증

- `go test ./...` 통과.
- `go test -tags=integration -run '^$' ./internal/api ./internal/db` 통과. DB/NATS 통합 테스트는 컴파일만 확인했으며 실제 Docker 기반 실행은 하지 못했다.
- `git diff --check` 통과.
- OpenAPI YAML은 현재 import, ICS source, bounded 목록, revision 및 reminder 계약을 반영한다.
- sqlc 재생성은 Windows Go toolchain의 `runtime/cgo`/`cc1.exe: 64-bit mode not compiled in` 오류로 완료하지 못했다. SQL과 repository 생성 코드는 수동으로 일치시켰으며 sqlc 성공으로 기록하지 않는다.

## 남은 제한

- DB/NATS 연동 동작, migration 12 적용, ICS import/export 실제 HTTP·DB 처리, 반복 과거 회차 회귀는 Docker 통합환경에서 아직 실행 검증하지 못했다.
- ICS 반복 규칙을 저장된 일정에 대한 규칙 교체 API로 편집하는 기능은 제공하지 않는다. 생성 시 제한된 회차를 구체화하고, 기존 회차는 `this`/`following` 범위로 수정한다.

## 통합 테스트 계약 갱신

- 이전 CI run 40835492381의 실패를 검토해 구형 테스트 계약을 갱신했다. 일괄 삭제의 foreign/missing ID 전체 거절과 outbox 무변경, Telegram 리마인더, clone 시작/종료 override를 확인하도록 수정했다.
- 수정 요청은 If-Match를 명시한다. 같은 revision에서 경쟁하는 두 PATCH는 하나만 성공하고 다른 요청은 412로 거절되어야 한다. 거절된 필드를 최신 revision으로 재시도한 뒤 두 변경이 보존되는 것을 검증한다. 동일 키 재전송에는 원래 revision을 유지해 저장된 응답이 재사용되는지도 검사한다.
- migration 12를 통합 fixture에 포함하고 계정 삭제 정리 테이블에 ICS preview/file-hash를 추가했다. 현재 로컬 통합 테스트는 컴파일만 확인했으며, 위 CI 실패가 이후 수정으로 해결됐다는 실제 DB/NATS 실행 증거는 아직 없다.
- 사용자 지시 이후 원격 푸시는 하지 않으며 변경은 로컬 커밋에만 기록한다.

## 2026-12-17 일정 출처별 조회 및 내보내기

- `GET /schedules`와 `GET /schedules.ics`에서 `source`를 생략하면 전체 출처를 조회한다. 지정할 경우 `manual`, `ai`, `ics` 중 하나만 허용한다. 빈 값, 중복, 미지원 값은 400을 반환한다.
- 출처별 ICS에는 일정이 없는 경우에도 첫 이벤트 앞에 달력 속성 `X-PLANNED-SOURCE`를 넣어 이전 서버의 전체 내보내기와 구분한다. 전체 내보내기 형식은 유지한다. 가져올 때 이 속성은 무시하고 출처는 `ics`로 기록한다.
- 소유자 및 기간 겹침 조건과 함께 SQL에서 출처를 제한하고 이후 페이지와 내보내기 한도를 적용한다. 출처가 없는 기존 커서 해시를 유지하며 출처를 바꾼 커서는 거절한다. 종일 일정은 표시 날짜가 겹쳐도 저장된 시작 시각이 조회 종료 시각 이후일 수 있어 페이지 이동 시 기간 판정은 SQL에 맡긴다.
- `go test ./...`, `go vet ./...`, `go build ./...` 통과. `go test -tags=integration -run '^$' ./...`로 통합 테스트 컴파일만 확인했다. MySQL 및 NATS 통합 실행은 남아 있다. 쿼리와 생성 코드 변경분을 sqlc v1.31.1의 변경 전후 생성 결과와 대조해 네 줄 모두 일치함을 확인했다.

## 2026-12-18 빈 시간 찾기

- `GET /schedules/availability`는 인증한 사용자의 지정 날짜와 시간대에서 확정 일정만 조회한다. 목록 필터를 적용하지 않는다. 종일은 달력 날짜로 판단하고 종료 시각이 없으면 시작부터 30분을 사용한다. 전날부터 이어지는 일정도 포함한다.
- 겹치거나 맞닿은 일정은 하나로 합친다. 각 빈 구간에 요청한 경과 시간이 들어가면 가장 이른 분 단위 시작과 종료, 구간의 끝을 UTC로 반환한다. 검색 경계가 사라지거나 두 번 나타나는 시각이면 422를 반환한다. 결과의 중복 현지 시각에는 earlier 또는 later를 표시한다. 일정이나 예약은 생성하지 않는다.
- 전용 쿼리는 소유자와 상태를 제한한 후 시간 계산에 필요한 세 열만 읽는다. 1,000건 초과 시 422로 중단한다. sqlc v1.31.1로 쿼리를 컴파일했고 기존 생성 파일의 별도 차이는 유지한 채 새 메서드와 인터페이스만 반영했다.
- Go 단위 테스트, vet, 빌드와 통합 테스트 컴파일을 확인했다. 메모리 SQLite에서 조회 조건을 별도 점검했다. 실제 MySQL 통합 테스트는 실행하지 않았다.

## 2026-12-18 주간 일정 부담과 겹침

- `GET /schedules/week-review`는 인증한 사용자의 `from_date`부터 `timezone` 현지 날짜로 7일을 반환한다. 종일을 포함한 확정·미정 수와 확정 종일 수를 구분하고 취소·삭제 일정은 제외한다.
- 확정 시간 일정만 날짜별로 잘라 실제 차지하는 시간과 두 건 이상 겹치는 시간을 각각 합산한 후 분 단위로 올린다. 종료가 없으면 30분으로 계산하고, 충돌 예시는 원래 시작 시각과 ID 순서로 최대 세 건을 반환한다. 누락된 종료는 응답에 null로 유지한다.
- 한 번의 쿼리로 5,001건까지 확인한다. 5,000건을 넘으면 부분 결과 없이 422와 `week_review_limit_exceeded`를 응답한다.
- Go 단위 테스트·빌드·vet, 통합 테스트 컴파일, sqlc v1.31.1 생성 결과 대조와 컴파일, OpenAPI YAML 파싱 및 메모리 SQLite 조회 조건 점검을 통과했다. MySQL 통합 테스트는 실행하지 않았다.

## 2026-12-18 겹친 일정 이동

- `GET /schedules/availability`에 `moving_id`와 `moving_revision`을 함께 보내면 소유권, 버전, 시간대와 소요 시간을 검증하고 선택한 한 건을 SQL 한도 적용 전에 제외한다. 기존 시작과 같은 제안은 빈 구간이 허용하면 1분 뒤로 조정한다.
- `POST /schedules/{id}/reschedule`은 If-Match와 Idempotency-Key가 필요하다. 본문에는 UTC Z 표기의 분 단위 시작만 받는다. 확정 시간지정 일정의 원래 경과 시간, 시간대와 리마인더를 유지한다. 종료가 없으면 30분을 확인하고 종료 값은 null로 유지한다. 반복 일정은 선택한 미래 회차만 바꾼다.
- 이동은 같은 사용자의 요청을 기존 mutation 테이블의 임시 키로 직렬화한다. 커밋 전에 임시 키를 지운다. 기존 단건 수정의 행 잠금과 버전 검사, outbox를 공유하며 요청 재생은 별도 연산으로 구분한다. 저장 직전에 자정을 넘는 종일 차단까지 다시 확인한다. 일반 일정 저장 정책은 그대로다.
- Go 단위 테스트, 빌드, vet와 통합 테스트 컴파일이 통과했다. sqlc v1.31.1 생성 결과와 변경된 쿼리를 대조하고 메모리 SQLite에서 조회 조건을 점검했다. 실제 MySQL의 동시 이동, 재전송 및 outbox 통합 테스트는 실행하지 않았다.
