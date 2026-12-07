// rv-secure-boot-soc top level: PicoRV32 + ROM/RAM/FLASH/OTP + UART + timer +
// SHA-256 accelerator + sysctl. Address decode comes from generated/memmap.vh.
`default_nettype none
module soc_top (
    input  wire       clk,
    input  wire       rst_n,
    input  wire [1:0] strap,
    output wire       uart_tx,
    input  wire       uart_rx,
    output wire       halt,
    output wire [7:0] halt_code,
    output wire       trap
);
    /* verilator lint_off UNUSEDPARAM */
    `include "memmap.vh"
    /* verilator lint_on UNUSEDPARAM */

    // ------------------------------------------------------------ CPU
    wire        mem_valid;
    /* verilator lint_off UNUSEDSIGNAL */
    wire        mem_instr;
    /* verilator lint_on UNUSEDSIGNAL */
    reg         mem_ready;
    wire [31:0] mem_addr, mem_wdata;
    wire [3:0]  mem_wstrb;
    reg  [31:0] mem_rdata;
    wire [31:0] irq;
    /* verilator lint_off UNUSEDSIGNAL */
    wire [31:0] eoi;
    wire        mem_la_read, mem_la_write;
    wire [31:0] mem_la_addr, mem_la_wdata;
    wire [3:0]  mem_la_wstrb;
    wire        pcpi_valid;
    wire [31:0] pcpi_insn, pcpi_rs1, pcpi_rs2;
    wire        trace_valid;
    wire [35:0] trace_data;
    /* verilator lint_on UNUSEDSIGNAL */

    picorv32 #(
        .ENABLE_COUNTERS(1),
        .ENABLE_COUNTERS64(1),
        .ENABLE_REGS_16_31(1),
        .ENABLE_REGS_DUALPORT(1),
        .LATCHED_MEM_RDATA(0),
        .TWO_STAGE_SHIFT(1),
        .BARREL_SHIFTER(1),
        .TWO_CYCLE_COMPARE(0),
        .TWO_CYCLE_ALU(0),
        .COMPRESSED_ISA(0),
        .CATCH_MISALIGN(1),
        .CATCH_ILLINSN(1),
        .ENABLE_PCPI(0),
        .ENABLE_MUL(0),
        .ENABLE_FAST_MUL(0),
        .ENABLE_DIV(0),
        .ENABLE_IRQ(1),
        .ENABLE_IRQ_QREGS(1),
        .ENABLE_IRQ_TIMER(1),
        .ENABLE_TRACE(0),
        .REGS_INIT_ZERO(1),
        .MASKED_IRQ(32'h0000_0000),
        // Only the three internal sources (timer, ebreak, bus error) are
        // latched. The peripheral lines are level-sensitive with w1c status
        // bits; latching them makes every interrupt fire twice (Bug #2 in
        // docs/INTERVIEW_NOTES.md, evidence in docs/bugs/).
        .LATCHED_IRQ(32'h0000_0007),
        .PROGADDR_RESET(ROM_BASE),
        // IRQ vector lives in RAM at offset 0x10 of the verified image so the
        // application owns its own handler (see docs/INTERVIEW_NOTES.md).
        .PROGADDR_IRQ(RAM_BASE + 32'h10),
        .STACKADDR(32'hffff_ffff)
    ) u_cpu (
        .clk(clk),
        .resetn(rst_n),
        .trap(trap),
        .mem_valid(mem_valid),
        .mem_instr(mem_instr),
        .mem_ready(mem_ready),
        .mem_addr(mem_addr),
        .mem_wdata(mem_wdata),
        .mem_wstrb(mem_wstrb),
        .mem_rdata(mem_rdata),
        .mem_la_read(mem_la_read),
        .mem_la_write(mem_la_write),
        .mem_la_addr(mem_la_addr),
        .mem_la_wdata(mem_la_wdata),
        .mem_la_wstrb(mem_la_wstrb),
        .pcpi_valid(pcpi_valid),
        .pcpi_insn(pcpi_insn),
        .pcpi_rs1(pcpi_rs1),
        .pcpi_rs2(pcpi_rs2),
        .pcpi_wr(1'b0),
        .pcpi_rd(32'd0),
        .pcpi_wait(1'b0),
        .pcpi_ready(1'b0),
        .irq(irq),
        .eoi(eoi),
        .trace_valid(trace_valid),
        .trace_data(trace_data)
    );

    // ------------------------------------------------------------ decode
    /* verilator lint_off UNSIGNED */
    wire sel_rom    = (mem_addr >= ROM_BASE)    && (mem_addr < ROM_BASE + ROM_SIZE);
    /* verilator lint_on UNSIGNED */
    wire sel_ram    = (mem_addr >= RAM_BASE)    && (mem_addr < RAM_BASE + RAM_SIZE);
    wire sel_flash  = (mem_addr >= FLASH_BASE)  && (mem_addr < FLASH_BASE + FLASH_SIZE);
    wire sel_otp    = (mem_addr >= OTP_BASE)    && (mem_addr < OTP_BASE + OTP_SIZE);
    wire sel_uart   = (mem_addr >= UART_BASE)   && (mem_addr < UART_BASE + UART_SIZE);
    wire sel_timer  = (mem_addr >= TIMER_BASE)  && (mem_addr < TIMER_BASE + TIMER_SIZE);
    wire sel_sha    = (mem_addr >= SHA256_BASE) && (mem_addr < SHA256_BASE + SHA256_SIZE);
    wire sel_sysctl = (mem_addr >= SYSCTL_BASE) && (mem_addr < SYSCTL_BASE + SYSCTL_SIZE);

    // One transaction = one cycle of mem_valid without ready, then ready.
    // Writes to ROM/FLASH/OTP are silently ignored (read-only).
    wire xfer = mem_valid && !mem_ready;
    wire is_write = |mem_wstrb;
    wire periph_we = xfer && is_write;
    wire periph_re = xfer && !is_write;

    wire [31:0] rom_rdata, ram_rdata, flash_rdata, otp_rdata;
    wire [31:0] uart_rdata, timer_rdata, sha_rdata, sysctl_rdata;

    rom_mem #(.WORDS(ROM_SIZE / 4), .PLUSARG("rom")) u_rom (
        .clk(clk), .en(xfer && sel_rom), .addr(mem_addr[$clog2(ROM_SIZE)-1:2]), .rdata(rom_rdata));
    ram_mem #(.WORDS(RAM_SIZE / 4)) u_ram (
        .clk(clk), .en(xfer && sel_ram), .addr(mem_addr[$clog2(RAM_SIZE)-1:2]),
        .wdata(mem_wdata), .wstrb(mem_wstrb), .rdata(ram_rdata));
    rom_mem #(.WORDS(FLASH_SIZE / 4), .PLUSARG("flash")) u_flash (
        .clk(clk), .en(xfer && sel_flash), .addr(mem_addr[$clog2(FLASH_SIZE)-1:2]), .rdata(flash_rdata));
    rom_mem #(.WORDS(OTP_SIZE / 4), .PLUSARG("otp")) u_otp (
        .clk(clk), .en(xfer && sel_otp), .addr(mem_addr[$clog2(OTP_SIZE)-1:2]), .rdata(otp_rdata));

    wire uart_irq, timer_irq, sha_irq;

    uart u_uart (
        .clk(clk), .rst_n(rst_n),
        .sel(sel_uart), .we(periph_we), .re(periph_re), .addr(mem_addr[11:0]),
        .wdata(mem_wdata), .wstrb(mem_wstrb), .rdata(uart_rdata),
        .tx(uart_tx), .rx(uart_rx), .irq(uart_irq));

    timer u_timer (
        .clk(clk), .rst_n(rst_n),
        .sel(sel_timer), .we(periph_we), .re(periph_re), .addr(mem_addr[11:0]),
        .wdata(mem_wdata), .wstrb(mem_wstrb), .rdata(timer_rdata), .irq(timer_irq));

    sha256_accel u_sha (
        .clk(clk), .rst_n(rst_n),
        .sel(sel_sha), .we(periph_we), .re(periph_re), .addr(mem_addr[11:0]),
        .wdata(mem_wdata), .wstrb(mem_wstrb), .rdata(sha_rdata), .irq(sha_irq));

    sysctl u_sysctl (
        .clk(clk), .rst_n(rst_n),
        .sel(sel_sysctl), .we(periph_we), .re(periph_re), .addr(mem_addr[11:0]),
        .wdata(mem_wdata), .wstrb(mem_wstrb), .rdata(sysctl_rdata),
        .strap(strap), .halt(halt), .halt_code(halt_code));

    // Peripheral rdata is combinational; memories are registered. Capture the
    // peripheral value in the same cycle we register ready so both arrive
    // together at the CPU.
    reg [31:0] periph_rdata_q;
    reg sel_rom_q, sel_ram_q, sel_flash_q, sel_otp_q;
    always @(posedge clk) begin
        if (!rst_n) begin
            mem_ready <= 1'b0;
            periph_rdata_q <= 32'd0;
            {sel_rom_q, sel_ram_q, sel_flash_q, sel_otp_q} <= 4'd0;
        end else begin
            mem_ready <= xfer;
            {sel_rom_q, sel_ram_q, sel_flash_q, sel_otp_q} <= {sel_rom, sel_ram, sel_flash, sel_otp};
            periph_rdata_q <= sel_uart   ? uart_rdata   :
                              sel_timer  ? timer_rdata  :
                              sel_sha    ? sha_rdata    :
                              sel_sysctl ? sysctl_rdata : 32'hDEAD_BEEF;
        end
    end

    always @(*) begin
        mem_rdata = sel_rom_q   ? rom_rdata   :
                    sel_ram_q   ? ram_rdata   :
                    sel_flash_q ? flash_rdata :
                    sel_otp_q   ? otp_rdata   : periph_rdata_q;
    end

    // IRQ bit positions come from the register map (generated/memmap.vh).
    reg [31:0] irq_vec;
    always @(*) begin
        irq_vec = 32'd0;
        irq_vec[IRQ_SHA256]  = sha_irq;
        irq_vec[IRQ_UART_RX] = uart_irq;
        irq_vec[IRQ_TIMER]   = timer_irq;
    end
    assign irq = irq_vec;
endmodule
`default_nettype wire
